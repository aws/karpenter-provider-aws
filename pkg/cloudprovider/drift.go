/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cloudprovider

import (
	"context"
	"fmt"
	"strings"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	nodeclaimutils "sigs.k8s.io/karpenter/pkg/utils/nodeclaim"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	cloudproviderevents "github.com/aws/karpenter-provider-aws/pkg/cloudprovider/events"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	AMIDrift                 cloudprovider.DriftReason = "AMIDrift"
	SubnetDrift              cloudprovider.DriftReason = "SubnetDrift"
	SecurityGroupDrift       cloudprovider.DriftReason = "SecurityGroupDrift"
	CapacityReservationDrift cloudprovider.DriftReason = "CapacityReservationDrift"
	PlacementGroupDrift      cloudprovider.DriftReason = "PlacementGroupDrift"
	NodeClassDrift           cloudprovider.DriftReason = "NodeClassDrift"
)

// Reasons a NodeClaim's AMI drift replaces the node instead of its root volume, besides the AMI's own
// status.amis[].inPlaceUpgrade reason. They are reported in events, not in status.
const (
	ReasonNoCompatibleAMI             = "NoCompatibleAMI"
	ReasonInPlaceUpgradeUnknown       = "InPlaceUpgradeUnknown"
	ReasonRootVolumeReplacementFailed = "RootVolumeReplacementFailed"
	ReasonNodeNotFound                = "NodeNotFound"
	ReasonInstanceNotRunning          = "InstanceNotRunning"
	ReasonBareMetal                   = "BareMetal"
	ReasonEnaSupport                  = "EnaSupport"
	ReasonSriovNetSupport             = "SriovNetSupport"
	ReasonTpmSupport                  = "TpmSupport"
	ReasonBootMode                    = "BootMode"
)

// InPlaceUpgradeUnknownTimeout is how long AMI drift waits for an AMI's unknown in-place upgrade result before it
// replaces the node, so a check that never completes delays a rollout instead of stalling it.
const InPlaceUpgradeUnknownTimeout = 15 * time.Minute

func (c *CloudProvider) driftStatus(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass) (cloudprovider.DriftStatus, error) {
	reason, err := c.isNodeClassDrifted(ctx, nodeClaim, nodeClass)
	if err != nil {
		return cloudprovider.DriftStatus{Action: cloudprovider.NoOp}, err
	}
	if reason == "" {
		return cloudprovider.DriftStatus{Action: cloudprovider.NoOp}, nil
	}
	if !options.FromContext(ctx).FeatureGates.RebootForDrift {
		return cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: reason}, nil
	}
	task, err := c.latestRootVolumeReplacementTask(ctx, nodeClaim)
	if err != nil {
		return cloudprovider.DriftStatus{Action: cloudprovider.NoOp}, err
	}
	// Core keeps the drift as it is and commits no other disruption while the task runs, whatever drifted, so the
	// instance is never terminated mid-swap. Answering Reboot instead could drain the node again once its reboot
	// succeeds, since the new boot ID gives the next reboot a new operation ID.
	if task != nil && !task.Finished() {
		return cloudprovider.DriftStatus{Action: cloudprovider.NoOp}, cloudprovider.NewDriftOperationInProgressError(
			serrors.Wrap(fmt.Errorf("root volume replacement task is running"), "task-id", task.ID))
	}
	if reason != AMIDrift || nodeClass.AMIDriftPolicy() != v1.AMIDriftPolicyReplaceRootVolume {
		return cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: reason}, nil
	}
	return c.amiDriftStatus(ctx, nodeClaim, nodeClass, task)
}

// amiDriftStatus resolves AMI drift by replacing the instance's root volume unless the instance's latest root volume
// replacement failed or an in-place upgrade check fails, including the authorization check on the target AMI.
func (c *CloudProvider) amiDriftStatus(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, task *rootvolume.Task) (cloudprovider.DriftStatus, error) {
	imageID, err := c.resolveAMI(ctx, nodeClaim, nodeClass)
	if err != nil {
		return cloudprovider.DriftStatus{Action: cloudprovider.NoOp}, fmt.Errorf("calculating ami drift, %w", err)
	}
	var reason string
	switch {
	case task != nil && task.Failed():
		reason = ReasonRootVolumeReplacementFailed
	// The instance already runs the AMI. status.imageID is updated once the task is observed.
	case task != nil && task.ImageID == imageID:
		return cloudprovider.DriftStatus{Action: cloudprovider.NoOp}, nil
	// For example, the AMI selector no longer matches the instance type's architecture.
	case imageID == "":
		reason = ReasonNoCompatibleAMI
	default:
		if reason, err = c.unsupportedInPlaceUpgradeReason(ctx, nodeClaim, nodeClass, imageID); err != nil {
			return cloudprovider.DriftStatus{Action: cloudprovider.NoOp}, err
		}
	}
	if reason != "" {
		c.recorder.Publish(cloudproviderevents.NodeClaimInPlaceUpgradeUnsupported(nodeClaim, reason))
		return cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: AMIDrift}, nil
	}
	return cloudprovider.DriftStatus{Action: cloudprovider.RebootNode, Reason: AMIDrift}, nil
}

// unsupportedInPlaceUpgradeReason returns the AMI-level or node-level check that keeps the NodeClaim from moving to the
// AMI in place, or "" when every check passes. It returns an error while the AMI's result is unknown, for up to
// InPlaceUpgradeUnknownTimeout.
func (c *CloudProvider) unsupportedInPlaceUpgradeReason(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, imageID string) (string, error) {
	ami, ok := lo.Find(nodeClass.Status.AMIs, func(ami v1.AMI) bool { return ami.ID == imageID })
	if !ok || ami.InPlaceUpgrade == nil {
		return "", serrors.Wrap(fmt.Errorf("in-place upgrade support for the ami isn't known yet"), "ami-id", imageID)
	}
	switch {
	case ami.InPlaceUpgrade.Supported == nil && c.clk.Since(ami.InPlaceUpgrade.LastTransitionTime.Time) < InPlaceUpgradeUnknownTimeout:
		return "", serrors.Wrap(fmt.Errorf("in-place upgrade support for the ami is unknown"), "ami-id", imageID)
	case ami.InPlaceUpgrade.Supported == nil:
		return ReasonInPlaceUpgradeUnknown, nil
	case !*ami.InPlaceUpgrade.Supported:
		return string(ami.InPlaceUpgrade.Reason), nil
	}
	return c.unsupportedNodeReason(ctx, nodeClaim, nodeClass, imageID)
}

// latestRootVolumeReplacementTask returns the instance's latest task. Only a reboot creates a task, so a NodeClaim that
// never rebooted needs no lookup.
func (c *CloudProvider) latestRootVolumeReplacementTask(ctx context.Context, nodeClaim *karpv1.NodeClaim) (*rootvolume.Task, error) {
	if nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting) == nil {
		return nil, nil
	}
	instanceID, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID)
	if err != nil {
		return nil, err
	}
	task, err := c.rootVolumeProvider.LatestTask(ctx, instanceID)
	if err != nil {
		return nil, fmt.Errorf("getting root volume replacement task, %w", err)
	}
	return task, nil
}

// unsupportedNodeReason returns the node-level check the NodeClaim fails for a swap to the AMI, or "" when it passes
// every check: the instance must be running and not bare metal, and the AMI must support the instance's ENA,
// sriov-net, NitroTPM and boot mode settings. Like the other drift checks, it compares the running instance with the
// EC2NodeClass. The AMI family and variant need no check here: a family change drifts the EC2NodeClass hash, and the
// AMI for the node's instance type keeps its variant.
func (c *CloudProvider) unsupportedNodeReason(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, imageID string) (string, error) {
	if _, err := nodeclaimutils.NodeForNodeClaim(ctx, c.kubeClient, nodeClaim); err != nil {
		if nodeclaimutils.IsNodeNotFoundError(err) {
			return ReasonNodeNotFound, nil
		}
		return "", fmt.Errorf("getting node, %w", err)
	}
	instance, err := c.getInstance(ctx, nodeClaim.Status.ProviderID)
	if err != nil {
		return "", err
	}
	if instance.State != ec2types.InstanceStateNameRunning {
		return ReasonInstanceNotRunning, nil
	}
	if strings.Contains(string(instance.Type), ".metal") {
		return ReasonBareMetal, nil
	}
	amis, err := c.amiProvider.List(ctx, nodeClass)
	if err != nil {
		return "", fmt.Errorf("listing amis, %w", err)
	}
	ami, ok := lo.Find(amis, func(ami amifamily.AMI) bool { return ami.AmiID == imageID })
	if !ok {
		return "", serrors.Wrap(fmt.Errorf("ami not found"), "ami-id", imageID)
	}
	return unsupportedAMIReason(instance, ami), nil
}

// unsupportedAMIReason returns the instance setting the AMI doesn't support, or "" when it supports all of them.
func unsupportedAMIReason(instance *instance.Instance, ami amifamily.AMI) string {
	switch {
	case instance.EnaSupport && !ami.EnaSupport:
		return ReasonEnaSupport
	case instance.SriovNetSupport && !ami.SriovNetSupport:
		return ReasonSriovNetSupport
	case instance.TpmSupport && !ami.TpmSupport:
		return ReasonTpmSupport
	case (ami.BootMode == ec2types.BootModeValuesUefi || ami.BootMode == ec2types.BootModeValuesLegacyBios) &&
		string(ami.BootMode) != string(instance.CurrentInstanceBootMode):
		return ReasonBootMode
	}
	return ""
}

func (c *CloudProvider) isNodeClassDrifted(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass) (cloudprovider.DriftReason, error) {
	// First check if the node class is statically drifted to save on API calls.
	if drifted := c.areStaticFieldsDrifted(nodeClaim, nodeClass); drifted != "" {
		return drifted, nil
	}
	// AMI drift can only be resolved in place when it is the only drift, so it is checked last.
	if options.FromContext(ctx).FeatureGates.RebootForDrift && nodeClass.AMIDriftPolicy() == v1.AMIDriftPolicyReplaceRootVolume {
		if drifted, err := c.isInstanceDrifted(ctx, nodeClaim, nodeClass); err != nil || drifted != "" {
			return drifted, err
		}
		return c.isAMIDrifted(ctx, nodeClaim, nodeClass)
	}
	amiDrifted, err := c.isAMIDrifted(ctx, nodeClaim, nodeClass)
	if err != nil {
		return "", err
	}
	if amiDrifted != "" {
		return amiDrifted, nil
	}
	return c.isInstanceDrifted(ctx, nodeClaim, nodeClass)
}

func (c *CloudProvider) isInstanceDrifted(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass) (cloudprovider.DriftReason, error) {
	instance, err := c.getInstance(ctx, nodeClaim.Status.ProviderID)
	if err != nil {
		return "", err
	}
	securitygroupDrifted, err := c.areSecurityGroupsDrifted(instance, nodeClass)
	if err != nil {
		return "", fmt.Errorf("calculating securitygroup drift, %w", err)
	}
	subnetDrifted, err := c.isSubnetDrifted(instance, nodeClass)
	if err != nil {
		return "", fmt.Errorf("calculating subnet drift, %w", err)
	}
	capacityReservationsDrifted, err := c.isCapacityReservationDrifted(ctx, nodeClaim.Status.ProviderID, instance, nodeClass)
	if err != nil {
		return "", fmt.Errorf("calculating capacity reservation drift, %w", err)
	}
	placementGroupDrifted := c.isPlacementGroupDrifted(ctx, nodeClaim, nodeClass)
	drifted := lo.FindOrElse([]cloudprovider.DriftReason{
		securitygroupDrifted,
		subnetDrifted,
		capacityReservationsDrifted,
		placementGroupDrifted,
	}, "", func(i cloudprovider.DriftReason) bool {
		return string(i) != ""
	})
	return drifted, nil
}

func (c *CloudProvider) isAMIDrifted(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass) (cloudprovider.DriftReason, error) {
	imageID, err := c.resolveAMI(ctx, nodeClaim, nodeClass)
	if err != nil {
		return "", fmt.Errorf("calculating ami drift, %w", err)
	}
	// Should never happen as ImageID is resolved when setting Launched status condition
	if nodeClaim.Status.ImageID == "" {
		return "", fmt.Errorf("calculating ami drift, no ami ID found in nodeClaim status")
	}
	if imageID != nodeClaim.Status.ImageID {
		return AMIDrift, nil
	}
	return "", nil
}

// resolveAMI returns the EC2NodeClass AMI for the NodeClaim's instance type, or "" when none is compatible with it.
func (c *CloudProvider) resolveAMI(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass) (string, error) {
	instanceTypeName := nodeClaim.Labels[corev1.LabelInstanceTypeStable]
	nodeInstanceType, err := c.instanceTypeProvider.Get(ctx, nodeClass, ec2types.InstanceType(instanceTypeName))
	if err != nil {
		return "", serrors.Wrap(fmt.Errorf("getting node instance type, %w", err), "instance-type", instanceTypeName)
	}
	if len(nodeClass.Status.AMIs) == 0 {
		return "", fmt.Errorf("no amis exist given constraints")
	}
	mappedAMIs := amifamily.MapToInstanceTypes([]*cloudprovider.InstanceType{nodeInstanceType}, nodeClass.Status.AMIs)
	imageID, _ := lo.First(lo.Keys(mappedAMIs))
	return imageID, nil
}

// Checks if the security groups are drifted, by comparing the subnet returned from the subnetProvider
// to the ec2 instance subnets
func (c *CloudProvider) isSubnetDrifted(instance *instance.Instance, nodeClass *v1.EC2NodeClass) (cloudprovider.DriftReason, error) {
	// subnets need to be found to check for drift
	if len(nodeClass.Status.Subnets) == 0 {
		return "", fmt.Errorf("no subnets are discovered")
	}

	_, found := lo.Find(nodeClass.Status.Subnets, func(subnet v1.Subnet) bool {
		return subnet.ID == instance.SubnetID
	})

	if !found {
		return SubnetDrift, nil
	}
	return "", nil
}

// Checks if the security groups are drifted, by comparing the security groups returned from the SecurityGroupProvider
// to the ec2 instance security groups
func (c *CloudProvider) areSecurityGroupsDrifted(ec2Instance *instance.Instance, nodeClass *v1.EC2NodeClass) (cloudprovider.DriftReason, error) {
	securityGroupIds := sets.New(lo.Map(nodeClass.Status.SecurityGroups, func(sg v1.SecurityGroup, _ int) string { return sg.ID })...)
	if len(securityGroupIds) == 0 {
		return "", fmt.Errorf("no security groups are present in the status")
	}

	if !securityGroupIds.Equal(sets.New(ec2Instance.SecurityGroupIDs...)) {
		return SecurityGroupDrift, nil
	}
	return "", nil
}

// Checks if capacity reservations are drifted, by comparing the capacity reservations persisted to the NodeClass to
// the instance's capacity reservation. When stale instance information isn't useful enough to determine drift, we
// skip the cache and fallback to the EC2 API.
// NOTE: We handle drift dynamically for capacity reservations rather than relying on the offerings inducing drift since
// a reserved instance may fall back to on-demand. Relying on offerings could result in drift occurring before fallback
// would cancel it out.
func (c *CloudProvider) isCapacityReservationDrifted(ctx context.Context, providerID string, i *instance.Instance, nodeClass *v1.EC2NodeClass) (cloudprovider.DriftReason, error) {
	if i.CapacityReservationDetails == nil {
		return "", nil
	}
	capacityReservationIDs := sets.New(lo.Map(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation, _ int) string { return cr.ID })...)
	if capacityReservationIDs.Has(i.CapacityReservationDetails.ID) {
		return "", nil
	}
	// skip the instance type cache to get up-to-date instance info
	i, err := c.getInstance(ctx, providerID, instance.SkipCache)
	if err != nil {
		return "", err
	}
	if i.CapacityReservationDetails != nil && !capacityReservationIDs.Has(i.CapacityReservationDetails.ID) {
		return CapacityReservationDrift, nil
	}
	return "", nil
}

// isPlacementGroupDrifted checks if the node's placement group ID label no longer matches the EC2NodeClass's
// resolved placement group. This covers scenarios where placementGroupSelector was added, removed, or changed.
func (c *CloudProvider) isPlacementGroupDrifted(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass) cloudprovider.DriftReason {
	nodeClaimPGID := nodeClaim.Labels[v1.LabelPlacementGroupID]
	var nodeClassPGID string
	if pg, _ := c.placementGroupProvider.Get(ctx, nodeClass); pg != nil {
		nodeClassPGID = pg.ID
	}
	if nodeClaimPGID != nodeClassPGID {
		return PlacementGroupDrift
	}
	return ""
}

func (c *CloudProvider) areStaticFieldsDrifted(nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass) cloudprovider.DriftReason {
	nodeClassHash, foundNodeClassHash := nodeClass.Annotations[v1.AnnotationEC2NodeClassHash]
	nodeClassHashVersion, foundNodeClassHashVersion := nodeClass.Annotations[v1.AnnotationEC2NodeClassHashVersion]
	nodeClaimHash, foundNodeClaimHash := nodeClaim.Annotations[v1.AnnotationEC2NodeClassHash]
	nodeClaimHashVersion, foundNodeClaimHashVersion := nodeClaim.Annotations[v1.AnnotationEC2NodeClassHashVersion]

	if !foundNodeClassHash || !foundNodeClaimHash || !foundNodeClassHashVersion || !foundNodeClaimHashVersion {
		return ""
	}
	// validate that the hash version for the EC2NodeClass is the same as the NodeClaim before evaluating for static drift
	if nodeClassHashVersion != nodeClaimHashVersion {
		return ""
	}
	return lo.Ternary(nodeClassHash != nodeClaimHash, NodeClassDrift, "")
}

func (c *CloudProvider) getInstance(ctx context.Context, providerID string, options ...instance.Options) (*instance.Instance, error) {
	// Get InstanceID to fetch from EC2
	instanceID, err := utils.ParseInstanceID(providerID)
	if err != nil {
		return nil, err
	}
	instance, err := c.instanceProvider.Get(ctx, instanceID, options...)
	if err != nil {
		return nil, fmt.Errorf("getting instance, %w", err)
	}
	return instance, nil
}
