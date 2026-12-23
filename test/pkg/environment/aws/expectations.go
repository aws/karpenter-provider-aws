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

package aws

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/aws/aws-sdk-go-v2/service/fis"
	fistypes "github.com/aws/aws-sdk-go-v2/service/fis/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	"github.com/samber/lo/mutable"
	"go.uber.org/multierr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	coretest "sigs.k8s.io/karpenter/pkg/test"

	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instanceprofile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Spot Interruption experiment details partially copied from
// https://github.com/aws/amazon-ec2-spot-interrupter/blob/main/pkg/itn/itn.go
const (
	fisRoleName    = "FISInterruptionRole"
	fisTargetLimit = 5
	spotITNAction  = "aws:ec2:send-spot-instance-interruptions"
)

func (env *Environment) ExpectWindowsIPAMEnabled() {
	GinkgoHelper()
	env.RequireVPCCNI("enable-windows-ipam=true")
	env.ExpectConfigMapDataOverridden(types.NamespacedName{Namespace: "kube-system", Name: "amazon-vpc-cni"}, map[string]string{
		"enable-windows-ipam": "true",
	})
}

func (env *Environment) ExpectWindowsIPAMDisabled() {
	GinkgoHelper()
	env.RequireVPCCNI("enable-windows-ipam=false")
	env.ExpectConfigMapDataOverridden(types.NamespacedName{Namespace: "kube-system", Name: "amazon-vpc-cni"}, map[string]string{
		"enable-windows-ipam": "false",
	})
}

func (env *Environment) ExpectInstance(nodeName string) Assertion {
	return Expect(env.GetInstance(nodeName))
}

func (env *Environment) ExpectIPv6ClusterDNS() string {
	GinkgoHelper()
	dnsService, err := env.Environment.KubeClient.CoreV1().Services("kube-system").Get(env.Context, "kube-dns", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		Skip(fmt.Sprintf("[unsupported:kube-dns-service] cluster %s has no kube-system/kube-dns Service", env.ClusterName))
	}
	Expect(err).ToNot(HaveOccurred())
	kubeDNSIP := net.ParseIP(dnsService.Spec.ClusterIP)
	Expect(kubeDNSIP.To4()).To(BeNil())
	return kubeDNSIP.String()
}

func (env *Environment) ExpectSpotInterruptionExperiment(instanceIDs ...string) *fistypes.Experiment {
	GinkgoHelper()
	template := &fis.CreateExperimentTemplateInput{
		Actions:        map[string]fistypes.CreateExperimentTemplateActionInput{},
		Targets:        map[string]fistypes.CreateExperimentTemplateTargetInput{},
		StopConditions: []fistypes.CreateExperimentTemplateStopConditionInput{{Source: aws.String("none")}},
		RoleArn:        env.ExpectSpotInterruptionRole().Arn,
		Description:    aws.String(fmt.Sprintf("trigger spot ITN for instances %v", instanceIDs)),
	}
	for j, ids := range lo.Chunk(instanceIDs, fisTargetLimit) {
		key := fmt.Sprintf("itn%d", j)
		template.Actions[key] = fistypes.CreateExperimentTemplateActionInput{
			ActionId: aws.String(spotITNAction),
			Parameters: map[string]string{
				// durationBeforeInterruption is the time before the instance is terminated, so we add 2 minutes
				"durationBeforeInterruption": "PT120S",
			},
			Targets: map[string]string{"SpotInstances": key},
		}
		template.Targets[key] = fistypes.CreateExperimentTemplateTargetInput{
			ResourceType:  aws.String("aws:ec2:spot-instance"),
			SelectionMode: aws.String("ALL"),
			ResourceArns: lo.Map(ids, func(id string, _ int) string {
				return fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", env.Region, env.ExpectAccountID(), id)
			}),
		}
	}
	experimentTemplate, err := env.FISAPI.CreateExperimentTemplate(env.Context, template)
	Expect(err).ToNot(HaveOccurred())
	experiment, err := env.FISAPI.StartExperiment(env.Context, &fis.StartExperimentInput{ExperimentTemplateId: experimentTemplate.ExperimentTemplate.Id})
	Expect(err).ToNot(HaveOccurred())
	env.expectExperimentActionsStarted(experiment.Experiment)
	return experiment.Experiment
}

func (env *Environment) expectExperimentActionsStarted(experiment *fistypes.Experiment) {
	GinkgoHelper()
	var failed *fistypes.ExperimentActionState
	Eventually(func(g Gomega) {
		out, err := env.FISAPI.GetExperiment(env.Context, &fis.GetExperimentInput{Id: experiment.Id})
		g.Expect(err).ToNot(HaveOccurred())
		for _, a := range out.Experiment.Actions {
			if a.State != nil && a.State.Status == fistypes.ExperimentActionStatusFailed {
				failed = a.State
				return
			}
			g.Expect(a.State).ToNot(BeNil())
			g.Expect(a.State.Status).To(BeElementOf(fistypes.ExperimentActionStatusRunning, fistypes.ExperimentActionStatusCompleted))
		}
	}).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(Succeed())
	if failed == nil {
		return
	}
	env.ExpectExperimentTemplateDeleted(lo.FromPtr(experiment.ExperimentTemplateId))
	if env.ExternalController != nil && strings.Contains(lo.FromPtr(failed.Reason), "Not enough privileges") {
		Skip(fmt.Sprintf("[unsupported:protected-instances] %s denied the FIS experiment on its instances: %s", env.ExternalController.Name, lo.FromPtr(failed.Reason)))
	}
	Fail(fmt.Sprintf("FIS experiment %s failed: %s", lo.FromPtr(experiment.Id), lo.FromPtr(failed.Reason)))
}

func (env *Environment) ExpectExperimentTemplateDeleted(id string) {
	GinkgoHelper()
	_, err := env.FISAPI.DeleteExperimentTemplate(env.Context, &fis.DeleteExperimentTemplateInput{
		Id: aws.String(id),
	})
	Expect(err).ToNot(HaveOccurred())
}

func (env *Environment) EventuallyExpectInstanceProfileExists(profileName string) iamtypes.InstanceProfile {
	GinkgoHelper()
	By(fmt.Sprintf("eventually expecting instance profile %s to exist", profileName))
	var instanceProfile iamtypes.InstanceProfile
	Eventually(func(g Gomega) {
		out, err := env.IAMAPI.GetInstanceProfile(env.Context, &iam.GetInstanceProfileInput{
			InstanceProfileName: aws.String(profileName),
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(out.InstanceProfile).ToNot(BeNil())
		g.Expect(out.InstanceProfile.InstanceProfileName).ToNot(BeNil())
		instanceProfile = lo.FromPtr(out.InstanceProfile)
	}).WithTimeout(20 * time.Second).Should(Succeed())
	return instanceProfile
}

func (env *Environment) EventuallyExpectInstanceProfilesNotFound(profileNames ...string) {
	GinkgoHelper()
	By(fmt.Sprintf("expecting instance profiles %v to not exist", profileNames))
	Eventually(func(g Gomega) {
		for _, profileName := range profileNames {
			_, err := env.IAMAPI.GetInstanceProfile(env.Context, &iam.GetInstanceProfileInput{
				InstanceProfileName: aws.String(profileName),
			})
			g.Expect(awserrors.IsNotFound(err)).To(BeTrue())
		}
	}).WithTimeout(30 * time.Second).Should(Succeed())
}

func (env *Environment) GetInstance(nodeName string) ec2types.Instance {
	node := env.GetNode(nodeName)
	return env.GetInstanceByID(env.ExpectParsedProviderID(node.Spec.ProviderID))
}

func (env *Environment) ExpectInstanceStopped(nodeName string) {
	GinkgoHelper()
	node := env.GetNode(nodeName)
	_, err := env.EC2API.StopInstances(env.Context, &ec2.StopInstancesInput{
		Force:       aws.Bool(true),
		InstanceIds: []string{env.ExpectParsedProviderID(node.Spec.ProviderID)},
	})
	skipIfProtectedInstance(err)
	Expect(err).To(Succeed())
}

func (env *Environment) ExpectInstanceTerminated(nodeName string) {
	GinkgoHelper()
	node := env.GetNode(nodeName)
	_, err := env.EC2API.TerminateInstances(env.Context, &ec2.TerminateInstancesInput{
		InstanceIds: []string{env.ExpectParsedProviderID(node.Spec.ProviderID)},
	})
	skipIfProtectedInstance(err)
	Expect(err).To(Succeed())
}

func skipIfProtectedInstance(err error) {
	GinkgoHelper()
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok && apiErr.ErrorCode() == "UnauthorizedOperation" && strings.Contains(apiErr.ErrorMessage(), "resource-based policy") {
		Skip(fmt.Sprintf("[unsupported:protected-instances] instance is protected by a resource-based policy: %s", strings.SplitN(apiErr.ErrorMessage(), " Encoded", 2)[0]))
	}
}

func (env *Environment) GetInstanceByID(instanceID string) ec2types.Instance {
	GinkgoHelper()
	instance, err := env.EC2API.DescribeInstances(env.Context, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(instance.Reservations).To(HaveLen(1))
	Expect(instance.Reservations[0].Instances).To(HaveLen(1))
	return instance.Reservations[0].Instances[0]
}

func (env *Environment) GetVolume(id string) ec2types.Volume {
	volumes := env.GetVolumes(id)
	Expect(volumes).To(HaveLen(1))
	return volumes[0]
}

func (env *Environment) GetVolumes(ids ...string) []ec2types.Volume {
	GinkgoHelper()
	dvo, err := env.EC2API.DescribeVolumes(env.Context, &ec2.DescribeVolumesInput{VolumeIds: ids})
	Expect(err).ToNot(HaveOccurred())

	return dvo.Volumes
}

func (env *Environment) GetNetworkInterface(id string) ec2types.NetworkInterface {
	networkInterfaces := env.GetNetworkInterfaces(id)
	Expect(networkInterfaces).To(HaveLen(1))
	return networkInterfaces[0]
}

func (env *Environment) GetNetworkInterfaces(ids ...string) []ec2types.NetworkInterface {
	GinkgoHelper()
	dnio, err := env.EC2API.DescribeNetworkInterfaces(env.Context, &ec2.DescribeNetworkInterfacesInput{NetworkInterfaceIds: ids})
	Expect(err).ToNot(HaveOccurred())
	return dnio.NetworkInterfaces
}

// EventuallyExpectBranchENIsDeleted deletes the cluster's detached branch ENIs and waits until none remain.
// The VPC resource controller only reclaims them every 30m, and they block deleting the cluster's subnets.
func (env *Environment) EventuallyExpectBranchENIsDeleted() {
	GinkgoHelper()
	By("waiting for the cluster's branch ENIs to be deleted")
	Eventually(func(g Gomega) {
		var enis []ec2types.NetworkInterface
		paginator := ec2.NewDescribeNetworkInterfacesPaginator(env.EC2API, &ec2.DescribeNetworkInterfacesInput{
			Filters: []ec2types.Filter{
				{Name: aws.String("description"), Values: []string{"aws-k8s-branch-eni"}},
				{Name: aws.String("tag:eks:eni:owner"), Values: []string{"eks-vpc-resource-controller"}},
				{Name: aws.String(fmt.Sprintf("tag:kubernetes.io/cluster/%s", env.ClusterName)), Values: []string{"owned"}},
			},
		})
		for paginator.HasMorePages() {
			out, err := paginator.NextPage(env.Context)
			g.Expect(err).ToNot(HaveOccurred())
			enis = append(enis, out.NetworkInterfaces...)
		}
		for _, eni := range enis {
			if eni.Status != ec2types.NetworkInterfaceStatusAvailable {
				continue
			}
			_, err := env.EC2API.DeleteNetworkInterface(env.Context, &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: eni.NetworkInterfaceId})
			if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok && apiErr.ErrorCode() == "InvalidNetworkInterfaceID.NotFound" {
				continue
			}
			g.Expect(err).ToNot(HaveOccurred())
		}
		g.Expect(lo.Map(enis, func(eni ec2types.NetworkInterface, _ int) string {
			return fmt.Sprintf("%s (%s)", aws.ToString(eni.NetworkInterfaceId), eni.Status)
		})).To(BeEmpty())
	}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
}

func FindNetworkInterface(interfaces []ec2types.InstanceNetworkInterface, networkCardIndex, deviceIndex int32) (ec2types.InstanceNetworkInterface, bool) {
	return lo.Find(interfaces, func(ni ec2types.InstanceNetworkInterface) bool {
		return ni.Attachment != nil &&
			ni.Attachment.NetworkCardIndex != nil && aws.ToInt32(ni.Attachment.NetworkCardIndex) == networkCardIndex &&
			ni.Attachment.DeviceIndex != nil && aws.ToInt32(ni.Attachment.DeviceIndex) == deviceIndex
	})
}

func (env *Environment) GetSpotInstance(id string) ec2types.SpotInstanceRequest {
	GinkgoHelper()
	siro, err := env.EC2API.DescribeSpotInstanceRequests(env.Context, &ec2.DescribeSpotInstanceRequestsInput{
		SpotInstanceRequestIds: []string{id},
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(siro.SpotInstanceRequests).To(HaveLen(1))
	return siro.SpotInstanceRequests[0]
}

func (env *Environment) DiscoveryTags() map[string]string {
	return map[string]string{"karpenter.sh/discovery": env.ClusterName}
}

func (env *Environment) subnetDiscoveryFilters() []ec2types.Filter {
	if len(env.SubnetIDs) > 0 {
		return []ec2types.Filter{{Name: aws.String("subnet-id"), Values: env.SubnetIDs}}
	}
	return tagFilters(env.DiscoveryTags())
}

func (env *Environment) securityGroupDiscoveryFilters() []ec2types.Filter {
	if len(env.SecurityGroupIDs) > 0 {
		return []ec2types.Filter{{Name: aws.String("group-id"), Values: env.SecurityGroupIDs}}
	}
	return tagFilters(env.DiscoveryTags())
}

func tagFilters(tags map[string]string) []ec2types.Filter {
	var filters []ec2types.Filter
	for key, val := range tags {
		filters = append(filters, ec2types.Filter{
			Name:   aws.String(fmt.Sprintf("tag:%s", key)),
			Values: []string{val},
		})
	}
	return filters
}

// GetSubnets returns all subnets matching the label selector
// mapped from AZ -> {subnet-ids...}
func (env *Environment) GetSubnets(tags map[string]string) map[string][]string {
	return env.getSubnets(tagFilters(tags))
}

func (env *Environment) DiscoveredSubnets() map[string][]string {
	return env.getSubnets(env.subnetDiscoveryFilters())
}

func (env *Environment) getSubnets(filters []ec2types.Filter) map[string][]string {
	subnets := map[string][]string{}
	input := &ec2.DescribeSubnetsInput{
		Filters: filters,
	}

	paginator := ec2.NewDescribeSubnetsPaginator(env.EC2API, input)
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(env.Context)
		if err != nil {
			Expect(err).To(BeNil())
		}

		for _, subnet := range output.Subnets {
			subnets[*subnet.AvailabilityZone] = append(subnets[*subnet.AvailabilityZone], *subnet.SubnetId)
		}
	}

	return subnets
}

// SubnetInfo is a simple struct for testing
type SubnetInfo struct {
	Name string
	ID   string
	ZoneInfo
}

// GetSubnetInfo returns all subnets matching the label selector
func (env *Environment) GetSubnetInfo(tags map[string]string) []SubnetInfo {
	return env.getSubnetInfo(tagFilters(tags))
}

func (env *Environment) DiscoveredSubnetInfo() []SubnetInfo {
	return env.getSubnetInfo(env.subnetDiscoveryFilters())
}

func (env *Environment) getSubnetInfo(filters []ec2types.Filter) []SubnetInfo {
	var subnetInfo []SubnetInfo
	input := &ec2.DescribeSubnetsInput{
		Filters: filters,
	}

	paginator := ec2.NewDescribeSubnetsPaginator(env.EC2API, input)
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(env.Context)
		if err != nil {
			Expect(err).To(BeNil())
		}

		subnetInfo = append(subnetInfo, lo.Map(output.Subnets, func(s ec2types.Subnet, _ int) SubnetInfo {
			elem := SubnetInfo{ID: aws.ToString(s.SubnetId)}
			if tag, ok := lo.Find(s.Tags, func(t ec2types.Tag) bool { return aws.ToString(t.Key) == "Name" }); ok {
				elem.Name = aws.ToString(tag.Value)
			}
			if info, ok := lo.Find(env.ZoneInfo, func(info ZoneInfo) bool {
				return aws.ToString(s.AvailabilityZone) == info.Zone
			}); ok {
				elem.ZoneInfo = info
			}
			return elem
		})...)
	}

	return subnetInfo
}

type SecurityGroup struct {
	ec2types.GroupIdentifier
	Tags []ec2types.Tag
}

// GetSecurityGroups returns all getSecurityGroups matching the label selector
func (env *Environment) GetSecurityGroups(tags map[string]string) []SecurityGroup {
	return env.getSecurityGroups(tagFilters(tags))
}

func (env *Environment) DiscoveredSecurityGroups() []SecurityGroup {
	return env.getSecurityGroups(env.securityGroupDiscoveryFilters())
}

func (env *Environment) getSecurityGroups(filters []ec2types.Filter) []SecurityGroup {
	var securityGroups []SecurityGroup
	input := &ec2.DescribeSecurityGroupsInput{
		Filters: filters,
	}

	paginator := ec2.NewDescribeSecurityGroupsPaginator(env.EC2API, input)
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(env.Context)
		if err != nil {
			Expect(err).To(BeNil())
		}

		for _, sg := range output.SecurityGroups {
			securityGroups = append(securityGroups, SecurityGroup{
				Tags:            sg.Tags,
				GroupIdentifier: ec2types.GroupIdentifier{GroupId: sg.GroupId, GroupName: sg.GroupName},
			})
		}
	}

	return securityGroups
}

func (env *Environment) ExpectMessagesCreated(msgs ...any) {
	GinkgoHelper()
	if env.SQSProvider == nil {
		Skip("[unsupported:interruption-queue] " + env.NoInterruptionQueueCause)
	}
	wg := &sync.WaitGroup{}
	mu := &sync.Mutex{}

	var err error
	for _, msg := range msgs {
		wg.Go(func() {
			defer GinkgoRecover()
			_, e := env.SQSProvider.SendMessage(env.Context, msg)
			if e != nil {
				mu.Lock()
				err = multierr.Append(err, e)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	Expect(err).To(Succeed())
}

func (env *Environment) ExpectParsedProviderID(providerID string) string {
	GinkgoHelper()
	providerIDSplit := strings.Split(providerID, "/")
	Expect(len(providerIDSplit)).ToNot(Equal(0))
	return providerIDSplit[len(providerIDSplit)-1]
}

func (env *Environment) K8sVersion() string {
	GinkgoHelper()

	return env.K8sVersionWithOffset(0)
}

func (env *Environment) K8sVersionWithOffset(offset int) string {
	GinkgoHelper()

	serverVersion, err := env.KubeClient.Discovery().ServerVersion()
	Expect(err).To(BeNil())
	minorVersion, err := strconv.Atoi(strings.TrimSuffix(serverVersion.Minor, "+"))
	Expect(err).To(BeNil())
	// Choose a minor version one lesser than the server's minor version. This ensures that we choose an AMI for
	// this test that wouldn't be selected as Karpenter's SSM default (therefore avoiding false positives), and also
	// ensures that we aren't violating version skew.
	return fmt.Sprintf("%s.%d", serverVersion.Major, minorVersion-offset)
}

func (env *Environment) K8sMinorVersion() int {
	GinkgoHelper()

	version, err := strconv.Atoi(strings.Split(env.K8sVersion(), ".")[1])
	Expect(err).ToNot(HaveOccurred())
	return version
}

func (env *Environment) GetAMIBySSMPath(ssmPath string) string {
	GinkgoHelper()

	parameter, err := env.SSMAPI.GetParameter(env.Context, &ssm.GetParameterInput{
		Name: aws.String(ssmPath),
	})
	Expect(err).To(BeNil())
	return *parameter.Parameter.Value
}

// getPinnedAMIPath returns any one valid pinned AMI path which is a child of the SSM path supplied
func (env *Environment) getPinnedAMIPath(ssmPath string) string {
	GinkgoHelper()

	paginator := ssm.NewGetParametersByPathPaginator(env.SSMAPI, &ssm.GetParametersByPathInput{
		Path:      aws.String(ssmPath),
		Recursive: aws.Bool(true),
	})
	var amiPath string
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(env.Context)
		Expect(err).ToNot(HaveOccurred())
		for _, param := range page.Parameters {
			name := aws.ToString(param.Name)
			// Get only the image_id path so we know what suffix to trim later
			if !strings.Contains(name, "recommended") && !strings.Contains(name, "latest") && strings.HasSuffix(name, "/image_id") {
				amiPath = name
				break
			}
		}
		if amiPath != "" {
			break
		}
	}
	Expect(amiPath).ToNot(BeEmpty(), "no pinned AMI version found under SSM path: %s", ssmPath)
	amiPath = strings.TrimSuffix(amiPath, "/image_id")
	return amiPath
}

// GetPinnedAMIVersion returns any one valid pinned AMI version for the AMI family supplied
func (env *Environment) GetPinnedAMIVersion(amiFamily string) string {
	GinkgoHelper()

	k8sVersion := env.K8sVersion()
	var ssmPath string
	switch amiFamily {
	case "al2023":
		ssmPath = fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2023/x86_64/standard", k8sVersion)
	case "al2":
		ssmPath = fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2", k8sVersion)
	case "bottlerocket":
		ssmPath = fmt.Sprintf("/aws/service/bottlerocket/aws-k8s-%s/x86_64", k8sVersion)
	}
	amiPath := env.getPinnedAMIPath(ssmPath)
	pathParts := strings.Split(amiPath, "/")
	var amiVersion string
	if strings.Contains(ssmPath, "bottlerocket") {
		amiVersion = pathParts[len(pathParts)-1]
	} else {
		lastPathPart := pathParts[len(pathParts)-1]
		parts := strings.Split(lastPathPart, "-")
		amiVersion = parts[len(parts)-1]
	}
	return amiVersion
}

func (env *Environment) GetDeprecatedAMI(amiID string, amifamily string) string {
	out, err := env.EC2API.DescribeImages(env.Context, &ec2.DescribeImagesInput{
		Filters: []ec2types.Filter{
			{
				Name:   lo.ToPtr(fmt.Sprintf("tag:%s", coretest.DiscoveryLabel)),
				Values: []string{env.K8sVersion()},
			},
			{
				Name:   lo.ToPtr("tag:amiFamily"),
				Values: []string{amifamily},
			},
		},
		IncludeDeprecated: lo.ToPtr(true),
	})
	Expect(err).To(BeNil())
	if len(out.Images) == 1 {
		return lo.FromPtr(out.Images[0].ImageId)
	}

	input := &ec2.CopyImageInput{
		SourceImageId: lo.ToPtr(amiID),
		Name:          lo.ToPtr(fmt.Sprintf("deprecated-%s-%s-%s", amiID, amifamily, env.K8sVersion())),
		SourceRegion:  lo.ToPtr(env.Region),
		TagSpecifications: []ec2types.TagSpecification{
			{ResourceType: ec2types.ResourceTypeImage, Tags: []ec2types.Tag{
				{
					Key:   lo.ToPtr(coretest.DiscoveryLabel),
					Value: lo.ToPtr(env.K8sVersion()),
				},
				{
					Key:   lo.ToPtr("amiFamily"),
					Value: lo.ToPtr(amifamily),
				},
			}},
		},
	}
	output, err := env.EC2API.CopyImage(env.Context, input)
	Expect(err).To(BeNil())

	deprecated, err := env.EC2API.EnableImageDeprecation(env.Context, &ec2.EnableImageDeprecationInput{
		ImageId:     output.ImageId,
		DeprecateAt: lo.ToPtr(time.Now()),
	})
	Expect(err).To(BeNil())
	Expect(lo.FromPtr(deprecated.Return)).To(BeTrue())

	return lo.FromPtr(output.ImageId)
}

func (env *Environment) EventuallyExpectRunInstances(instanceInput *ec2.RunInstancesInput) ec2types.Reservation {
	GinkgoHelper()
	// implement IMDSv2
	instanceInput.MetadataOptions = &ec2types.InstanceMetadataOptionsRequest{
		HttpEndpoint: "enabled",
		HttpTokens:   "required",
	}
	var reservation ec2types.Reservation
	Eventually(func(g Gomega) {
		out, err := env.EC2API.RunInstances(env.Context, instanceInput)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(out.Instances).ToNot(BeEmpty())
		reservation = ec2types.Reservation{
			Instances: out.Instances,
		}
	}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
	return reservation
}

func (env *Environment) ExpectSpotInterruptionRole() *iamtypes.Role {
	GinkgoHelper()
	out, err := env.IAMAPI.GetRole(env.Context, &iam.GetRoleInput{
		RoleName: aws.String(fisRoleName),
	})
	if awserrors.IsNotFound(err) {
		Skip(fmt.Sprintf("[unsupported:fis] IAM role %s does not exist", fisRoleName))
	}
	Expect(err).ToNot(HaveOccurred())
	return out.Role
}

func (env *Environment) ExpectAccountID() string {
	GinkgoHelper()
	identity, err := env.STSAPI.GetCallerIdentity(env.Context, &sts.GetCallerIdentityInput{})
	Expect(err).ToNot(HaveOccurred())
	return aws.ToString(identity.Account)
}

// ExpectInstanceProfileCreated creates an instance profile holding roleName. Register ExpectInstanceProfileDeleted
// before calling it, so that a failure partway through doesn't leak the profile.
func (env *Environment) ExpectInstanceProfileCreated(instanceProfileName, roleName string) {
	GinkgoHelper()
	By("creating an instance profile")
	createInstanceProfile := &iam.CreateInstanceProfileInput{
		InstanceProfileName: aws.String(instanceProfileName),
		Tags: []iamtypes.Tag{
			{
				Key:   aws.String(coretest.DiscoveryLabel),
				Value: aws.String(env.ClusterName),
			},
			// The sweeper only selects expired instance profiles tagged with its region
			{
				Key:   aws.String(corev1.LabelTopologyRegion),
				Value: aws.String(env.Region),
			},
		},
	}
	By("adding the karpenter role to new instance profile")
	_, err := env.IAMAPI.CreateInstanceProfile(env.Context, createInstanceProfile)
	Expect(awserrors.IgnoreAlreadyExists(err)).ToNot(HaveOccurred())
	addInstanceProfile := &iam.AddRoleToInstanceProfileInput{
		InstanceProfileName: aws.String(instanceProfileName),
		RoleName:            aws.String(roleName),
	}
	_, err = env.IAMAPI.AddRoleToInstanceProfile(env.Context, addInstanceProfile)
	Expect(ignoreAlreadyContainsRole(err)).ToNot(HaveOccurred())
}

// ExpectInstanceProfileDeleted removes every role from the instance profile and deletes it. It's a no-op if the
// profile doesn't exist. The variadic argument is ignored. It keeps the old (name, roleName) calls compiling.
func (env *Environment) ExpectInstanceProfileDeleted(instanceProfileName string) {
	GinkgoHelper()
	By(fmt.Sprintf("deleting instance profile %s", instanceProfileName))
	Eventually(func(g Gomega) {
		g.Expect(env.deleteInstanceProfile(instanceProfileName)).To(Succeed())
	}).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}

func (env *Environment) deleteInstanceProfile(instanceProfileName string) error {
	out, err := env.IAMAPI.GetInstanceProfile(env.Context, &iam.GetInstanceProfileInput{
		InstanceProfileName: aws.String(instanceProfileName),
	})
	if err != nil {
		return awserrors.IgnoreNotFound(err)
	}
	for _, role := range out.InstanceProfile.Roles {
		if _, err = env.IAMAPI.RemoveRoleFromInstanceProfile(env.Context, &iam.RemoveRoleFromInstanceProfileInput{
			InstanceProfileName: aws.String(instanceProfileName),
			RoleName:            role.RoleName,
		}); awserrors.IgnoreNotFound(err) != nil {
			return err
		}
	}
	_, err = env.IAMAPI.DeleteInstanceProfile(env.Context, &iam.DeleteInstanceProfileInput{
		InstanceProfileName: aws.String(instanceProfileName),
	})
	return awserrors.IgnoreNotFound(err)
}

func ignoreAlreadyContainsRole(err error) error {
	if err != nil {
		if strings.Contains(err.Error(), "Cannot exceed quota for InstanceSessionsPerInstanceProfile") {
			return nil
		}
	}
	return err
}

// ExpectInterruptibleCapacityAllocationCreated allocates interruptible capacity from the source reservation and returns the
// ID of the resulting interruptible reservation.
func ExpectInterruptibleCapacityAllocationCreated(
	ctx context.Context,
	ec2api *ec2.Client,
	sourceReservationID string,
	interruptibleCapacity int32,
) string {
	GinkgoHelper()
	_, err := ec2api.CreateInterruptibleCapacityReservationAllocation(ctx, &ec2.CreateInterruptibleCapacityReservationAllocationInput{
		CapacityReservationId: &sourceReservationID,
		InstanceCount:         lo.ToPtr(interruptibleCapacity),
	})
	Expect(err).ToNot(HaveOccurred())

	// the create IODCR API doesn't return the IODCR ID, so we have to describe the source reservation
	var out *ec2.DescribeCapacityReservationsOutput
	Eventually(func(g Gomega) {
		out, err = ec2api.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{
			CapacityReservationIds: []string{sourceReservationID},
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(out).To(Not(BeNil()))
		Expect(len(out.CapacityReservations)).To(Equal(1))
		Expect(out.CapacityReservations[0].InterruptibleCapacityAllocation).To(Not(BeNil()))
	}).WithTimeout(15 * time.Second).WithPolling(2 * time.Second).Should(Succeed())

	return *out.CapacityReservations[0].InterruptibleCapacityAllocation.InterruptibleCapacityReservationId
}

func ExpectModifyInterruptibleCapacity(
	ctx context.Context,
	ec2api *ec2.Client,
	sourceReservationId string,
	targetInterruptibleCapacity int32,
) {
	GinkgoHelper()
	_, err := ec2api.UpdateInterruptibleCapacityReservationAllocation(ctx, &ec2.UpdateInterruptibleCapacityReservationAllocationInput{
		CapacityReservationId: lo.ToPtr(sourceReservationId),
		TargetInstanceCount:   lo.ToPtr(targetInterruptibleCapacity),
	})
	Expect(err).ToNot(HaveOccurred())
}

func ExpectInterruptibleAndSourceCapacityCanceled(
	ctx context.Context,
	ec2api *ec2.Client,
	sourceReservationId string,
	interrutibleReservationID string,
) {
	GinkgoHelper()
	// the reservations were never created if the BeforeAll failed
	if sourceReservationId == "" {
		return
	}
	_, err := ec2api.UpdateInterruptibleCapacityReservationAllocation(ctx, &ec2.UpdateInterruptibleCapacityReservationAllocationInput{
		CapacityReservationId: lo.ToPtr(sourceReservationId),
		TargetInstanceCount:   aws.Int32(0),
	})
	Expect(err).To(Or(
		BeNil(),
		MatchError(ContainSubstring("doesn't have an active interruptible capacity allocation")),
	))

	// instances in IODCRs take 2 minutes to terminate and reclaim
	Eventually(func(g Gomega) {
		out, err := ec2api.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{
			CapacityReservationIds: []string{interrutibleReservationID},
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(out).To(Not(BeNil()))
		g.Expect(len(out.CapacityReservations)).To(Equal(1))
		g.Expect(out.CapacityReservations[0].State).To(Equal(ec2types.CapacityReservationStateCancelled))
	}).WithTimeout(4 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

	// there can be transient delays in when IODCR capacity is fully reclaimed and when the source ODCR can be canceled
	// if we directly try to cancel the source reservation we'll see error "has an active interruptible capacity allocation"
	Eventually(func(g Gomega) {
		_, err := ec2api.CancelCapacityReservation(ctx, &ec2.CancelCapacityReservationInput{
			CapacityReservationId: &sourceReservationId,
		})
		g.Expect(err).ToNot(HaveOccurred())
	}).WithTimeout(4 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}

// capacityReservationFamilies are the instance families E2E capacity reservations are drawn from. Each contributes its large
// and xlarge sizes, and all of them satisfy the default NodePool's requirements.
var capacityReservationFamilies = []string{
	"m5", "m5a", "m6i", "m6a", "m7i", "m7a", "m6g", "m7g",
	"c5", "c6i", "c6a", "c7i", "c7g",
	"r5", "r6i",
}

type CapacityReservation struct {
	ID           string
	InstanceType string
	Zone         string
}

// ExpectCapacityReservationCreated creates a targeted ODCR for a random instance type and zone. Creating an ODCR for any
// single offering is frequently ICE'd, so offerings are tried in a random order, which also keeps concurrent suites from
// contending for the same one.
func (env *Environment) ExpectCapacityReservationCreated(capacity int32) CapacityReservation {
	GinkgoHelper()
	type offering struct{ instanceType, zone string }
	var offerings []offering
	for _, family := range capacityReservationFamilies {
		for _, size := range []string{"large", "xlarge"} {
			for _, zone := range env.capacityReservationZones() {
				offerings = append(offerings, offering{instanceType: fmt.Sprintf("%s.%s", family, size), zone: zone})
			}
		}
	}
	mutable.Shuffle(offerings)
	for _, o := range offerings {
		cr, err := env.tryCreateCapacityReservation(o.instanceType, o.zone, capacity, nil)
		Expect(err).ToNot(HaveOccurred())
		if cr != nil {
			return *cr
		}
	}
	Fail("failed to create a capacity reservation, all offerings had insufficient capacity")
	return CapacityReservation{}
}

// ExpectCapacityReservationPairCreated creates ODCRs for the large and xlarge sizes of a random instance family in the same
// zone, for tests that rely on the large being the cheaper of the two.
func (env *Environment) ExpectCapacityReservationPairCreated(largeCapacity, xlargeCapacity int32) (CapacityReservation, CapacityReservation) {
	GinkgoHelper()
	type offering struct{ family, zone string }
	var offerings []offering
	for _, family := range capacityReservationFamilies {
		for _, zone := range env.capacityReservationZones() {
			offerings = append(offerings, offering{family: family, zone: zone})
		}
	}
	mutable.Shuffle(offerings)
	for _, o := range offerings {
		large, err := env.tryCreateCapacityReservation(o.family+".large", o.zone, largeCapacity, nil)
		Expect(err).ToNot(HaveOccurred())
		if large == nil {
			continue
		}
		xlarge, err := env.tryCreateCapacityReservation(o.family+".xlarge", o.zone, xlargeCapacity, nil)
		if err != nil || xlarge == nil {
			ExpectCapacityReservationsCanceled(env.Context, env.EC2API, large.ID)
		}
		Expect(err).ToNot(HaveOccurred())
		if xlarge != nil {
			return *large, *xlarge
		}
	}
	Fail("failed to create a pair of capacity reservations, all offerings had insufficient capacity")
	return CapacityReservation{}, CapacityReservation{}
}

// capacityReservationZones returns the availability zones covered by the cluster's discovery subnets
func (env *Environment) capacityReservationZones() []string {
	return lo.Uniq(lo.FilterMap(env.DiscoveredSubnetInfo(), func(s SubnetInfo, _ int) (string, bool) {
		return s.Zone, s.ZoneType == "availability-zone"
	}))
}

// ExpectCapacityReservationCreatedIn creates a targeted ODCR for the given instance type and zone
func (env *Environment) ExpectCapacityReservationCreatedIn(instanceType, zone string, capacity int32) CapacityReservation {
	GinkgoHelper()
	cr, err := env.tryCreateCapacityReservation(instanceType, zone, capacity, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(cr).ToNot(BeNil(), fmt.Sprintf("insufficient capacity for a %s reservation in %s", instanceType, zone))
	return *cr
}

// ExpectCapacityReservationCreatedEndingAt creates a targeted ODCR for the given instance type and zone that ends at end
func (env *Environment) ExpectCapacityReservationCreatedEndingAt(instanceType, zone string, capacity int32, end time.Time) CapacityReservation {
	GinkgoHelper()
	cr, err := env.tryCreateCapacityReservation(instanceType, zone, capacity, &end)
	Expect(err).ToNot(HaveOccurred())
	Expect(cr).ToNot(BeNil(), fmt.Sprintf("insufficient capacity for a %s reservation in %s", instanceType, zone))
	return *cr
}

// ExpectCapacityReservationFilled launches instances outside Karpenter into the reservation until EC2 reports it full,
// like another tool sharing the reservation would. The instances use the image and subnet of like, have no user data and
// never join the cluster. It returns their IDs.
func (env *Environment) ExpectCapacityReservationFilled(cr CapacityReservation, like ec2types.Instance) []string {
	GinkgoHelper()
	out, err := env.EC2API.DescribeCapacityReservations(env.Context, &ec2.DescribeCapacityReservationsInput{CapacityReservationIds: []string{cr.ID}})
	Expect(err).ToNot(HaveOccurred())
	Expect(out.CapacityReservations).To(HaveLen(1))
	count := lo.FromPtr(out.CapacityReservations[0].AvailableInstanceCount)
	Expect(count).To(BeNumerically(">", 0))
	reservation := env.EventuallyExpectRunInstances(&ec2.RunInstancesInput{
		ImageId:      like.ImageId,
		InstanceType: ec2types.InstanceType(cr.InstanceType),
		SubnetId:     like.SubnetId,
		MinCount:     lo.ToPtr(count),
		MaxCount:     lo.ToPtr(count),
		CapacityReservationSpecification: &ec2types.CapacityReservationSpecification{
			CapacityReservationTarget: &ec2types.CapacityReservationTarget{CapacityReservationId: lo.ToPtr(cr.ID)},
		},
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeInstance,
			Tags:         env.capacityReservationTags(),
		}},
	})
	ids := lo.Map(reservation.Instances, func(i ec2types.Instance, _ int) string { return lo.FromPtr(i.InstanceId) })
	By(fmt.Sprintf("filled capacity reservation %s with instances %v", cr.ID, ids))
	Eventually(func(g Gomega) {
		out, err := env.EC2API.DescribeCapacityReservations(env.Context, &ec2.DescribeCapacityReservationsInput{CapacityReservationIds: []string{cr.ID}})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(out.CapacityReservations).To(HaveLen(1))
		g.Expect(lo.FromPtr(out.CapacityReservations[0].AvailableInstanceCount)).To(BeZero())
	}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	return ids
}

// capacityReservationTags tags every E2E reservation with its cluster, plus any tags in CAPACITY_RESERVATION_TAGS
// (k1=v1,k2=v2), so leaked reservations can be found and canceled.
func (env *Environment) capacityReservationTags() []ec2types.Tag {
	tags := []ec2types.Tag{{Key: lo.ToPtr("testing/cluster"), Value: lo.ToPtr(env.ClusterName)}}
	for _, kv := range strings.Split(os.Getenv("CAPACITY_RESERVATION_TAGS"), ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && k != "" {
			tags = append(tags, ec2types.Tag{Key: lo.ToPtr(k), Value: lo.ToPtr(v)})
		}
	}
	return tags
}

// tryCreateCapacityReservation returns a nil reservation if the offering can't currently be reserved
func (env *Environment) tryCreateCapacityReservation(instanceType, zone string, capacity int32, end *time.Time) (*CapacityReservation, error) {
	input := &ec2.CreateCapacityReservationInput{
		InstanceCount:         lo.ToPtr(capacity),
		InstanceType:          lo.ToPtr(instanceType),
		InstancePlatform:      ec2types.CapacityReservationInstancePlatformLinuxUnix,
		AvailabilityZone:      lo.ToPtr(zone),
		InstanceMatchCriteria: ec2types.InstanceMatchCriteriaTargeted,
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeCapacityReservation,
			Tags:         env.capacityReservationTags(),
		}},
	}
	if end != nil {
		input.EndDateType = ec2types.EndDateTypeLimited
		input.EndDate = end
	}
	out, err := env.EC2API.CreateCapacityReservation(env.Context, input)
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok && lo.Contains([]string{"InsufficientInstanceCapacity", "Unsupported"}, apiErr.ErrorCode()) {
		GinkgoWriter.Printf("Skipping capacity reservation for %s in %s: %s\n", instanceType, zone, apiErr.ErrorCode())
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	By(fmt.Sprintf("created capacity reservation %s for %s in %s", *out.CapacityReservation.CapacityReservationId, instanceType, zone))
	return &CapacityReservation{ID: *out.CapacityReservation.CapacityReservationId, InstanceType: instanceType, Zone: zone}, nil
}

func ExpectCapacityReservationsCanceled(ctx context.Context, ec2api *ec2.Client, reservationIDs ...string) {
	GinkgoHelper()
	for _, id := range lo.Compact(reservationIDs) {
		_, err := ec2api.CancelCapacityReservation(ctx, &ec2.CancelCapacityReservationInput{
			CapacityReservationId: &id,
		})
		Expect(err).ToNot(HaveOccurred())
	}
}

// Creates a role with the provided name. The appropriate policies and trust policy are configured to ensure nodes with
// this role may join the cluster. Additionally, an AccessEntry is created for the role to ensure nodes are authorized
// to join the cluster.
func (env *Environment) EventuallyExpectNodeRoleCreated(roleName string) {
	GinkgoHelper()
	if _, err := env.IAMAPI.GetRole(env.Context, &iam.GetRoleInput{
		RoleName: aws.String(roleName),
	}); err == nil {
		return
	}

	// Create new role with trust policy
	trustPolicy := `{
        "Version": "2012-10-17",
        "Statement": [
            {
                "Effect": "Allow",
                "Principal": {
                    "Service": "ec2.amazonaws.com"
                },
                "Action": "sts:AssumeRole"
            }
        ]
    }`

	// Create new role with same trust policy
	_, err := env.IAMAPI.CreateRole(env.Context, &iam.CreateRoleInput{
		RoleName:                 aws.String(roleName),
		AssumeRolePolicyDocument: aws.String(trustPolicy),
		Tags: []iamtypes.Tag{
			{
				Key:   aws.String(coretest.DiscoveryLabel),
				Value: aws.String(env.ClusterName),
			},
		},
	})
	Expect(awserrors.IgnoreAlreadyExists(err)).ToNot(HaveOccurred())

	requiredPolicies := []string{
		"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryPullOnly",
		"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
		"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
		"arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore",
	}

	// Attach all required policies
	for _, policyArn := range requiredPolicies {
		_, err = env.IAMAPI.AttachRolePolicy(env.Context, &iam.AttachRolePolicyInput{
			RoleName:  aws.String(roleName),
			PolicyArn: aws.String(policyArn),
		})
		Expect(err).ToNot(HaveOccurred())
	}

	// Verify role exists and has access entry
	Eventually(func(g Gomega) {
		// Verify role exists
		verifyRole, err := env.IAMAPI.GetRole(env.Context, &iam.GetRoleInput{
			RoleName: aws.String(roleName),
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(verifyRole.Role).ToNot(BeNil())
	}).Should(Succeed())

	Eventually(func(g Gomega) {
		_, err = env.EKSAPI.CreateAccessEntry(env.Context, &eks.CreateAccessEntryInput{
			ClusterName:  aws.String(env.ClusterName),
			PrincipalArn: aws.String(fmt.Sprintf("arn:aws:iam::%s:role/%s", env.ExpectAccountID(), roleName)),
			Type:         aws.String("EC2_LINUX"),
		})
		g.Expect(err).ToNot(HaveOccurred())
	}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
}

// ExpectNodeRoleDeleted deletes a role made by EventuallyExpectNodeRoleCreated, its access entry, and everything that
// would block DeleteRole. It's a no-op for parts that don't exist, so register it before creating the role.
func (env *Environment) ExpectNodeRoleDeleted(roleName string) {
	GinkgoHelper()
	By(fmt.Sprintf("deleting node role %s", roleName))
	// Checked last, so an STS or EKS error can't stop the IAM cleanup
	accessEntryErr := env.deleteNodeRoleAccessEntry(roleName)
	// Retried because DeleteRole can conflict with a profile Karpenter is still creating or deleting
	Eventually(func(g Gomega) {
		g.Expect(env.deleteRole(roleName)).To(Succeed())
	}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	Expect(accessEntryErr).ToNot(HaveOccurred())
}

func (env *Environment) deleteNodeRoleAccessEntry(roleName string) error {
	identity, err := env.STSAPI.GetCallerIdentity(env.Context, &sts.GetCallerIdentityInput{})
	if err != nil {
		return err
	}
	_, err = env.EKSAPI.DeleteAccessEntry(env.Context, &eks.DeleteAccessEntryInput{
		ClusterName:  aws.String(env.ClusterName),
		PrincipalArn: aws.String(fmt.Sprintf("arn:aws:iam::%s:role/%s", aws.ToString(identity.Account), roleName)),
	})
	if _, ok := lo.ErrorsAs[*ekstypes.ResourceNotFoundException](err); ok {
		return nil
	}
	return err
}

// EventuallyExpectNodeRoleCreated never adds inline policies, so there are none to delete.
func (env *Environment) deleteRole(roleName string) error {
	if err := env.deleteRoleInstanceProfiles(roleName); err != nil {
		return err
	}
	if err := env.detachRolePolicies(roleName); err != nil {
		return err
	}
	_, err := env.IAMAPI.DeleteRole(env.Context, &iam.DeleteRoleInput{RoleName: aws.String(roleName)})
	return awserrors.IgnoreNotFound(err)
}

// A spec that fails before its EC2NodeClass is finalized leaves Karpenter's instance profile holding the role.
// The role is unique to the spec, so any profile holding it is safe to delete. Karpenter creates its profiles under
// the cluster's path, so listing that path finds them without ListInstanceProfilesForRole.
func (env *Environment) deleteRoleInstanceProfiles(roleName string) error {
	profiles := iam.NewListInstanceProfilesPaginator(env.IAMAPI, &iam.ListInstanceProfilesInput{
		PathPrefix: aws.String(instanceprofile.FormatPath("karpenter", env.Region, env.ClusterName)),
	})
	for profiles.HasMorePages() {
		out, err := profiles.NextPage(env.Context)
		if err != nil {
			return err
		}
		for _, profile := range out.InstanceProfiles {
			if !lo.ContainsBy(profile.Roles, func(r iamtypes.Role) bool { return lo.FromPtr(r.RoleName) == roleName }) {
				continue
			}
			if err = env.deleteInstanceProfile(lo.FromPtr(profile.InstanceProfileName)); err != nil {
				return err
			}
		}
	}
	return nil
}

// detachRolePolicies detaches the role's managed policies. The CI role can only detach the four node policies that
// EventuallyExpectNodeRoleCreated attaches, so any other policy fails with AccessDenied.
func (env *Environment) detachRolePolicies(roleName string) error {
	attached := iam.NewListAttachedRolePoliciesPaginator(env.IAMAPI, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(roleName)})
	for attached.HasMorePages() {
		out, err := attached.NextPage(env.Context)
		if err != nil {
			return awserrors.IgnoreNotFound(err)
		}
		for _, policy := range out.AttachedPolicies {
			if _, err = env.IAMAPI.DetachRolePolicy(env.Context, &iam.DetachRolePolicyInput{
				RoleName:  aws.String(roleName),
				PolicyArn: policy.PolicyArn,
			}); awserrors.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

// ExpectTestSecurityGroupCreated creates an empty security group in the cluster's VPC and returns its ID. It has no
// karpenter.sh/discovery tag, so only a NodeClass that selects it by ID uses it. It is deleted on cleanup.
func (env *Environment) ExpectTestSecurityGroupCreated(name string) string {
	GinkgoHelper()
	cluster, err := env.EKSAPI.DescribeCluster(env.Context, &eks.DescribeClusterInput{Name: aws.String(env.ClusterName)})
	Expect(err).ToNot(HaveOccurred())
	out, err := env.EC2API.CreateSecurityGroup(env.Context, &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String(name),
		Description: aws.String("End-to-end test security group, deleted after the test"),
		VpcId:       cluster.Cluster.ResourcesVpcConfig.VpcId,
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeSecurityGroup,
			Tags: []ec2types.Tag{
				{Key: aws.String(coretest.DiscoveryLabel), Value: aws.String(env.ClusterName)},
				{Key: aws.String("creation-date"), Value: aws.String(time.Now().Format(time.RFC3339))},
			},
		}},
	})
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(func() {
		// ENIs of terminated instances can hold the group for a little while after the nodes are gone, and the VPC CNI
		// can leave an ENI it attached to a terminated instance available, so those are deleted too
		Eventually(func(g Gomega) {
			enis, err := env.EC2API.DescribeNetworkInterfaces(env.Context, &ec2.DescribeNetworkInterfacesInput{Filters: []ec2types.Filter{
				{Name: aws.String("group-id"), Values: []string{aws.ToString(out.GroupId)}},
				{Name: aws.String("status"), Values: []string{string(ec2types.NetworkInterfaceStatusAvailable)}},
			}})
			g.Expect(err).ToNot(HaveOccurred())
			for _, eni := range enis.NetworkInterfaces {
				if strings.HasPrefix(aws.ToString(eni.Description), "aws-K8S-") {
					_, err = env.EC2API.DeleteNetworkInterface(env.Context, &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: eni.NetworkInterfaceId})
					g.Expect(awserrors.IgnoreNotFound(err)).ToNot(HaveOccurred())
				}
			}
			_, err = env.EC2API.DeleteSecurityGroup(env.Context, &ec2.DeleteSecurityGroupInput{GroupId: out.GroupId})
			if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok && apiErr.ErrorCode() == "InvalidGroup.NotFound" {
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
		}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
	})
	return aws.ToString(out.GroupId)
}

func (env *Environment) ExpectSecurityGroupDeleted(groupID *string) {
	GinkgoHelper()
	By("deleting security group created for test")
	_, err := env.EC2API.DeleteSecurityGroup(env.Context, &ec2.DeleteSecurityGroupInput{
		GroupId: groupID,
	})
	Expect(awserrors.IgnoreNotFound(err)).ToNot(HaveOccurred())
}

func (env *Environment) ExpectEFADevicePluginCreated() {
	GinkgoHelper()
	env.ExpectCreated(&appsv1.DaemonSet{
		ObjectMeta: coretest.ObjectMeta(metav1.ObjectMeta{
			Name:      "aws-efa-k8s-device-plugin-daemonset",
			Namespace: "kube-system",
		}),
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"name": "aws-efa-k8s-device-plugin",
				},
			},
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
				Type: appsv1.RollingUpdateDaemonSetStrategyType,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: coretest.ObjectMeta(metav1.ObjectMeta{
					Annotations: map[string]string{
						"scheduler.alpha.kubernetes.io/critical-pod": "",
					},
					Labels: map[string]string{
						"name": "aws-efa-k8s-device-plugin",
					},
				}),
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{
						"aws.amazon.com/efa": "true",
					},
					Tolerations: []corev1.Toleration{
						{
							Key:      "CriticalAddonsOnly",
							Operator: corev1.TolerationOpExists,
						},
						{
							Key:      "aws.amazon.com/efa",
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
					PriorityClassName: "system-node-critical",
					HostNetwork:       true,
					Containers: []corev1.Container{
						{
							Name:  "aws-efea-k8s-device-plugin",
							Image: "602401143452.dkr.ecr.us-west-2.amazonaws.com/eks/aws-efa-k8s-device-plugin:v0.3.3",
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: lo.ToPtr(false),
								Capabilities: &corev1.Capabilities{
									Drop: []corev1.Capability{"ALL"},
								},
								RunAsNonRoot: lo.ToPtr(false),
							},
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "device-plugin",
									MountPath: "/var/lib/kubelet/device-plugins",
								},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "device-plugin",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{
									Path: "/var/lib/kubelet/device-plugins",
								},
							},
						},
					},
				},
			},
		},
	})
}

func ExpectPlacementGroupCreated(ctx context.Context, ec2api *ec2.Client, name string, strategy ec2types.PlacementStrategy, partitionCount ...int32) string {
	GinkgoHelper()
	input := &ec2.CreatePlacementGroupInput{
		GroupName: lo.ToPtr(name),
		Strategy:  strategy,
	}
	if len(partitionCount) > 0 {
		input.PartitionCount = lo.ToPtr(partitionCount[0])
	}
	out, err := ec2api.CreatePlacementGroup(ctx, input)
	Expect(err).ToNot(HaveOccurred())
	return lo.FromPtr(out.PlacementGroup.GroupId)
}

func ExpectPlacementGroupDeleted(ctx context.Context, ec2api *ec2.Client, name string) {
	GinkgoHelper()
	_, err := ec2api.DeletePlacementGroup(ctx, &ec2.DeletePlacementGroupInput{
		GroupName: lo.ToPtr(name),
	})
	Expect(err).ToNot(HaveOccurred())
}

func (env *Environment) EventuallyExpectClusterToZonalShift(zoneId string) {
	GinkgoHelper()
	By(fmt.Sprintf("expecting zonal shift on cluster %s away from %s", env.ClusterName, zoneId))
	Eventually(func(g Gomega) {
		g.Expect(env.ZonalShiftProvider.UpdateZonalShifts(env.Context)).To(Succeed())
		shifted := env.ZonalShiftProvider.IsZonalShifted(env.Context, zoneId)
		g.Expect(shifted).To(BeTrue())
	}).WithTimeout(60 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
}

func (env *Environment) EventuallyExpectClusterToNotHaveZonalShift(zoneId string) {
	GinkgoHelper()
	By(fmt.Sprintf("expecting no zonal shift on cluster %s away from %s", env.ClusterName, zoneId))
	Eventually(func(g Gomega) {
		g.Expect(env.ZonalShiftProvider.UpdateZonalShifts(env.Context)).To(Succeed())
		shifted := env.ZonalShiftProvider.IsZonalShifted(env.Context, zoneId)
		g.Expect(shifted).To(BeFalse())
	}).WithTimeout(60 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
}
