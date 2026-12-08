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

package nodeclass

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	nodeclaimutils "sigs.k8s.io/karpenter/pkg/utils/nodeclaim"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/arczonalshift"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	// inPlaceUpgradeRequeueInterval matches the AMI reconciler, so snapshot sharing and product code changes made
	// outside Karpenter are seen as soon as the AMIs are.
	inPlaceUpgradeRequeueInterval = 5 * time.Minute
	// inPlaceUpgradeRetryInterval is how soon checks that couldn't complete run again.
	inPlaceUpgradeRetryInterval = time.Minute
	// maxRootVolumeReplacementCandidates is how many of the EC2NodeClass's instances are described to find a running one.
	maxRootVolumeReplacementCandidates = 50
)

// rootVolumeReplacementTaskTaggingMessage names the permissions a swap needs when CreateReplaceRootVolumeTask is only
// denied with the task tags.
const rootVolumeReplacementTaskTaggingMessage = "Controller isn't authorized to tag the replace-root-volume-task it creates " +
	"(ec2:CreateTags with ec2:CreateAction=CreateReplaceRootVolumeTask, and ec2:CreateReplaceRootVolumeTask on " +
	"replace-root-volume-task/* with the cluster's request tags)"

// InPlaceUpgrade reports, on each status.amis entry, whether a running instance's root volume can be replaced with one
// restored from that AMI. It runs the AMI-level checks, then dry runs the calls a swap to each AMI that passes them
// makes. It runs after the AMI reconciler. Its results only decide between replacing root volumes and replacing
// nodes, so it never returns an error or sets a condition: a check that can't complete leaves the AMI's result
// unknown and runs again soon, without backing off AMI resolution, validation or launches.
type InPlaceUpgrade struct {
	clk                clock.Clock
	kubeClient         client.Client
	cloudProvider      cloudprovider.CloudProvider
	amiProvider        amifamily.Provider
	ec2api             sdk.EC2API
	zonalShiftProvider arczonalshift.Provider
	cache              *cache.Cache
	dryRunDisabled     bool
}

func NewInPlaceUpgradeReconciler(clk clock.Clock, kubeClient client.Client, cloudProvider cloudprovider.CloudProvider, amiProvider amifamily.Provider,
	ec2api sdk.EC2API, zonalShiftProvider arczonalshift.Provider, cache *cache.Cache, dryRunDisabled bool) *InPlaceUpgrade {
	return &InPlaceUpgrade{
		clk:                clk,
		kubeClient:         kubeClient,
		cloudProvider:      cloudProvider,
		amiProvider:        amiProvider,
		ec2api:             ec2api,
		zonalShiftProvider: zonalShiftProvider,
		cache:              cache,
		dryRunDisabled:     dryRunDisabled,
	}
}

func (r *InPlaceUpgrade) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	if !options.FromContext(ctx).FeatureGates.RebootForDrift || nodeClass.AMIDriftPolicy() != v1.AMIDriftPolicyReplaceRootVolume {
		for i := range nodeClass.Status.AMIs {
			nodeClass.Status.AMIs[i].InPlaceUpgrade = nil
		}
		return reconcile.Result{}, nil
	}
	if len(nodeClass.Status.AMIs) == 0 {
		return reconcile.Result{}, nil
	}
	results, err := r.results(ctx, nodeClass)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed checking in-place upgrade support")
	}
	now := r.clk.Now()
	for i := range nodeClass.Status.AMIs {
		nodeClass.Status.AMIs[i].InPlaceUpgrade = transition(nodeClass.Status.AMIs[i].InPlaceUpgrade, results[nodeClass.Status.AMIs[i].ID], now)
	}
	return reconcile.Result{RequeueAfter: lo.Ternary(err != nil, inPlaceUpgradeRetryInterval, inPlaceUpgradeRequeueInterval)}, nil
}

// transition returns the AMI's new result, which is unknown when it is nil, and keeps lastTransitionTime while the
// result is unchanged.
func transition(previous, result *v1.InPlaceUpgrade, now time.Time) *v1.InPlaceUpgrade {
	next := lo.FromPtr(result)
	next.LastTransitionTime = metav1.NewTime(now)
	if previous != nil && equality.Semantic.DeepEqual(previous.Supported, next.Supported) && previous.Reason == next.Reason && previous.Message == next.Message {
		next.LastTransitionTime = previous.LastTransitionTime
	}
	return &next
}

// results returns the in-place upgrade result of each AMI, keyed by AMI ID. An AMI without a result is unknown, which
// is the case for every AMI whose checks didn't complete when it returns an error.
func (r *InPlaceUpgrade) results(ctx context.Context, nodeClass *v1.EC2NodeClass) (map[string]*v1.InPlaceUpgrade, error) {
	amis, err := r.amiProvider.List(ctx, nodeClass)
	if err != nil {
		return nil, fmt.Errorf("listing amis, %w", err)
	}
	results, err := r.amiResults(ctx, amis)
	if err != nil || r.dryRunDisabled {
		return results, err
	}
	supported := lo.PickBy(results, func(_ string, result *v1.InPlaceUpgrade) bool { return lo.FromPtr(result.Supported) })
	if len(supported) == 0 {
		return results, nil
	}
	// The results of AMIs that passed the AMI-level checks are unknown until their dry runs complete.
	unsupported := lo.OmitByKeys(results, lo.Keys(supported))
	nodeClaim, instanceID, err := r.runningInstance(ctx, nodeClass)
	if err != nil {
		return unsupported, err
	}
	// The CreateReplaceRootVolumeTask statement is scoped by the instance's tags, so the dry runs need an instance. With
	// no running instance there is nothing to swap either, so the AMI-level results stand until one runs.
	if nodeClaim == nil {
		return results, nil
	}
	tags, err := utils.GetTags(nodeClass, nodeClaim, options.FromContext(ctx).ClusterName)
	if err != nil {
		return unsupported, fmt.Errorf("getting tags, %w", err)
	}
	for _, imageID := range lo.Keys(supported) {
		message, err := r.authorization(ctx, nodeClass, instanceID, imageID, tags)
		if err != nil {
			return unsupported, err
		}
		if message != "" {
			unsupported[imageID] = &v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: message}
		}
	}
	return lo.Assign(supported, unsupported), nil
}

// amiResults runs the checks that depend only on the AMI: it must have no product codes and the account must be able
// to create a volume from its root snapshot.
func (r *InPlaceUpgrade) amiResults(ctx context.Context, amis amifamily.AMIs) (map[string]*v1.InPlaceUpgrade, error) {
	readable, err := r.readableSnapshots(ctx, amis)
	// Product codes need no call, so those AMIs keep their result when the snapshot check can't complete.
	unknown := err != nil && !awserrors.IsUnauthorizedOperationError(err)
	results := map[string]*v1.InPlaceUpgrade{}
	for _, ami := range amis {
		switch {
		case ami.HasProductCodes:
			results[ami.AmiID] = &v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonProductCodes}
		case unknown:
		case err != nil:
			results[ami.AmiID] = &v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: unauthorizedMessage("ec2:DescribeSnapshots", err)}
		case !readable.Has(ami.RootSnapshotID):
			results[ami.AmiID] = &v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}
		default:
			results[ami.AmiID] = &v1.InPlaceUpgrade{Supported: lo.ToPtr(true)}
		}
	}
	if unknown {
		return results, fmt.Errorf("describing snapshots, %w", err)
	}
	return results, nil
}

// readableSnapshots returns the AMIs' root snapshots the account can create volumes from.
func (r *InPlaceUpgrade) readableSnapshots(ctx context.Context, amis amifamily.AMIs) (sets.Set[string], error) {
	snapshotIDs := lo.Uniq(lo.FilterMap(amis, func(ami amifamily.AMI, _ int) (string, bool) {
		return ami.RootSnapshotID, ami.RootSnapshotID != "" && !ami.HasProductCodes
	}))
	readable := sets.New[string]()
	if len(snapshotIDs) == 0 {
		return readable, nil
	}
	// A snapshot-id filter leaves out snapshots the account can't see. Passing SnapshotIds instead fails the whole call
	// with InvalidSnapshot.NotFound when any one of them isn't shared with the account.
	pager := ec2.NewDescribeSnapshotsPaginator(r.ec2api, &ec2.DescribeSnapshotsInput{
		Filters: []ec2types.Filter{{Name: aws.String("snapshot-id"), Values: snapshotIDs}},
	})
	for pager.HasMorePages() {
		out, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, snapshot := range out.Snapshots {
			readable.Insert(lo.FromPtr(snapshot.SnapshotId))
		}
	}
	return readable, nil
}

// runningInstance returns a NodeClaim on the EC2NodeClass whose instance is running outside a zonal-shifted zone, and
// that instance's ID. Instances in a shifted zone are skipped so the dry runs don't add calls against an impaired zone.
func (r *InPlaceUpgrade) runningInstance(ctx context.Context, nodeClass *v1.EC2NodeClass) (*karpv1.NodeClaim, string, error) {
	nodeClaims, err := nodeclaimutils.ListManaged(ctx, r.kubeClient, r.cloudProvider, nodeclaimutils.ForNodeClass(nodeClass))
	if err != nil {
		return nil, "", fmt.Errorf("listing nodeclaims for nodeclass, %w", err)
	}
	byInstanceID := candidates(nodeClaims)
	if len(byInstanceID) == 0 {
		return nil, "", nil
	}
	out, err := r.ec2api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("instance-id"), Values: lo.Keys(byInstanceID)},
			{Name: aws.String("instance-state-name"), Values: []string{string(ec2types.InstanceStateNameRunning)}},
		},
	})
	if err != nil {
		return nil, "", fmt.Errorf("describing instances, %w", err)
	}
	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			if instance.Placement != nil && r.zonalShiftProvider.IsZonalShifted(ctx, lo.FromPtr(instance.Placement.AvailabilityZoneId)) {
				continue
			}
			if nodeClaim, ok := byInstanceID[lo.FromPtr(instance.InstanceId)]; ok {
				return nodeClaim, lo.FromPtr(instance.InstanceId), nil
			}
		}
	}
	return nil, "", nil
}

// candidates returns up to maxRootVolumeReplacementCandidates NodeClaims that have an instance and aren't deleting,
// keyed by instance ID. One running instance is enough, so a few candidates keep the filter small.
func candidates(nodeClaims []*karpv1.NodeClaim) map[string]*karpv1.NodeClaim {
	byInstanceID := map[string]*karpv1.NodeClaim{}
	for _, nodeClaim := range nodeClaims {
		if len(byInstanceID) == maxRootVolumeReplacementCandidates {
			break
		}
		if id, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID); err == nil && nodeClaim.DeletionTimestamp.IsZero() {
			byInstanceID[id] = nodeClaim
		}
	}
	return byInstanceID
}

// authorization dry runs the calls a swap to the AMI makes and returns a message naming the call the controller isn't
// authorized to make, or "" when it is authorized for all of them.
func (r *InPlaceUpgrade) authorization(ctx context.Context, nodeClass *v1.EC2NodeClass, instanceID, imageID string, tags map[string]string) (string, error) {
	message, err := r.cached(nodeClass, "", tags, func() (string, error) {
		_, err := r.ec2api.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{
			DryRun:  aws.Bool(true),
			Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
		}, noRetry)
		return dryRun(ctx, "ec2:DescribeReplaceRootVolumeTasks", err)
	})
	if err != nil || message != "" {
		return message, err
	}
	// The image statement can be scoped (for example by ec2:Owner), so each AMI is checked on its own.
	return r.cached(nodeClass, imageID, tags, func() (string, error) {
		createTask := func(tagged bool) error {
			input := &ec2.CreateReplaceRootVolumeTaskInput{
				DryRun:                   aws.Bool(true),
				InstanceId:               aws.String(instanceID),
				ImageId:                  aws.String(imageID),
				DeleteReplacedRootVolume: aws.Bool(true),
			}
			if tagged {
				input.TagSpecifications = []ec2types.TagSpecification{{
					ResourceType: ec2types.ResourceTypeReplaceRootVolumeTask,
					Tags:         utils.EC2MergeTags(tags),
				}}
			}
			_, err := r.ec2api.CreateReplaceRootVolumeTask(ctx, input, noRetry)
			return err
		}
		taggedErr := createTask(true)
		message, err := dryRun(ctx, "ec2:CreateReplaceRootVolumeTask", taggedErr)
		if err != nil || message == "" {
			return message, err
		}
		// EC2 denies the whole call when only tagging the task is denied, so a dry run without tags tells them apart.
		if awserrors.IsDryRunError(createTask(false)) {
			_, reason := awserrors.ToReasonMessage(taggedErr)
			return fmt.Sprintf("%s: %s", rootVolumeReplacementTaskTaggingMessage, reason), nil
		}
		return message, nil
	})
}

// cached returns the cached dry run result, or runs the dry runs and caches a result they reached.
func (r *InPlaceUpgrade) cached(nodeClass *v1.EC2NodeClass, imageID string, tags map[string]string, run func() (string, error)) (string, error) {
	key := fmt.Sprintf("%s:%016x", nodeClass.Name, lo.Must(hashstructure.Hash([]any{
		"InPlaceUpgrade",
		imageID,
		tags,
	}, hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})))
	if val, ok := r.cache.Get(key); ok {
		return val.(string), nil
	}
	message, err := run()
	if err != nil {
		return "", err
	}
	r.cache.SetDefault(key, message)
	return message, nil
}

// Adding NopRetryer to avoid aggressive retry when rate limited
func noRetry(o *ec2.Options) { o.Retryer = aws.NopRetryer{} }

// dryRun turns a dry run's error into a result: "" on DryRunOperation, a message naming the action on
// UnauthorizedOperation, and an error otherwise.
func dryRun(ctx context.Context, action string, err error) (string, error) {
	err = awserrors.IgnoreDryRunError(err)
	if err == nil {
		return "", nil
	}
	if awserrors.IgnoreUnauthorizedOperationError(err) != nil {
		// Dry run should only ever return UnauthorizedOperation or DryRunOperation so if we receive any other error
		// it would be an unexpected state
		return "", fmt.Errorf("validating %s authorization, %w", action, err)
	}
	log.FromContext(ctx).Error(err, fmt.Sprintf("unauthorized to call %s", action))
	return unauthorizedMessage(action, err), nil
}

func unauthorizedMessage(action string, err error) string {
	_, message := awserrors.ToReasonMessage(err)
	return fmt.Sprintf("Controller isn't authorized to call %s: %s", action, message)
}
