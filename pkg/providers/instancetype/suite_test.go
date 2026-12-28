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

package instancetype_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"dario.cat/mergo"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/arczonalshift"
	arczonalshifttypes "github.com/aws/aws-sdk-go-v2/service/arczonalshift/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/object"
	"github.com/awslabs/operatorpkg/status"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	clock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpv1alpha1 "sigs.k8s.io/karpenter/pkg/apis/v1alpha1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/state/prediction"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"

	"sigs.k8s.io/karpenter/pkg/utils/resources"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	"github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype/offering"
	"github.com/aws/karpenter-provider-aws/pkg/providers/placementgroup"
	"github.com/aws/karpenter-provider-aws/pkg/test"
)

var ctx context.Context
var env *coretest.Environment
var awsEnv *test.Environment
var fakeClock *clock.FakeClock
var prov *provisioning.Provisioner
var cluster *state.Cluster
var cloudProvider *cloudprovider.CloudProvider

func TestAWS(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "InstanceTypeProvider")
}

var _ = BeforeSuite(func() {
	env = coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithCRDs(v1alpha1.CRDs...))
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true)}}))
	ctx = options.ToContext(ctx, test.Options())
	awsEnv = test.NewEnvironment(ctx, env)
	fakeClock = &clock.FakeClock{}
	cloudProvider = cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, events.NewRecorder(&record.FakeRecorder{}),
		env.Client, awsEnv.AMIProvider, awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.InstanceTypeStore, lo.ToPtr(""), awsEnv.RootVolumeProvider)
	cluster = state.NewCluster(fakeClock, env.Client, cloudProvider)
	prov = provisioning.NewProvisioner(env.Client, events.NewRecorder(&record.FakeRecorder{}), cloudProvider, cluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client), prediction.NewStore(env.Client))
})

var _ = AfterSuite(func() {
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = BeforeEach(func() {
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true)}}))
	ctx = options.ToContext(ctx, test.Options())
	cluster.Reset()
	awsEnv.Reset()
})

var _ = AfterEach(func() {
	ExpectCleanedUp(ctx, env.Client)
})

var _ = Describe("InstanceTypeProvider", func() {
	var nodeClass, windowsNodeClass *v1.EC2NodeClass
	var nodePool, windowsNodePool *karpv1.NodePool
	BeforeEach(func() {
		nodeClass = test.EC2NodeClass(
			v1.EC2NodeClass{
				Status: v1.EC2NodeClassStatus{
					InstanceProfile: "test-profile",
					SecurityGroups: []v1.SecurityGroup{
						{
							ID: "sg-test1",
						},
						{
							ID: "sg-test2",
						},
						{
							ID: "sg-test3",
						},
					},
					Subnets: []v1.Subnet{
						{
							ID:   "subnet-test1",
							Zone: "test-zone-1a",
						},
						{
							ID:   "subnet-test2",
							Zone: "test-zone-1b",
						},
						{
							ID:   "subnet-test3",
							Zone: "test-zone-1c",
						},
					},
				},
			},
		)
		nodeClass.StatusConditions().SetTrue(status.ConditionReady)
		nodePool = coretest.NodePool(karpv1.NodePool{
			Spec: karpv1.NodePoolSpec{
				Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
							{
								Key:      karpv1.CapacityTypeLabelKey,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{karpv1.CapacityTypeOnDemand},
							},
						},
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				},
			},
		})
		windowsNodeClass = test.EC2NodeClass(v1.EC2NodeClass{
			Spec: v1.EC2NodeClassSpec{
				AMISelectorTerms: []v1.AMISelectorTerm{{
					Alias: "windows2022@latest",
				}},
			},
			Status: v1.EC2NodeClassStatus{
				InstanceProfile: "test-profile",
				SecurityGroups:  nodeClass.Status.SecurityGroups,
				Subnets:         nodeClass.Status.Subnets,
				AMIs: []v1.AMI{
					{
						ID: "ami-window-test1",
						Requirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
							{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Windows)}},
							{Key: corev1.LabelWindowsBuild, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.Windows2022Build}},
						},
					},
				},
			},
		})
		windowsNodeClass.StatusConditions().SetTrue(status.ConditionReady)
		windowsNodePool = coretest.NodePool(karpv1.NodePool{
			Spec: karpv1.NodePoolSpec{
				Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
							{
								Key:      karpv1.CapacityTypeLabelKey,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{karpv1.CapacityTypeOnDemand},
							},
						},
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(windowsNodeClass).Group,
							Kind:  object.GVK(windowsNodeClass).Kind,
							Name:  windowsNodeClass.Name,
						},
					},
				},
			},
		})
		_, err := awsEnv.SubnetProvider.List(ctx, nodeClass) // Hydrate the subnet cache
		Expect(err).To(BeNil())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
	})

	It("should support individual instance type labels", func() {
		ExpectApplied(ctx, env.Client, nodePool, windowsNodePool, nodeClass, windowsNodeClass)

		nodeSelector := map[string]string{
			// Well known
			karpv1.NodePoolLabelKey:        nodePool.Name,
			corev1.LabelTopologyRegion:     fake.DefaultRegion,
			corev1.LabelTopologyZone:       "test-zone-1a",
			corev1.LabelInstanceTypeStable: "g4dn.8xlarge",
			corev1.LabelOSStable:           "linux",
			corev1.LabelArchStable:         "amd64",
			karpv1.CapacityTypeLabelKey:    "on-demand",
			// Well Known to AWS
			v1.LabelInstanceTenancy:                      "default",
			v1.LabelInstanceHypervisor:                   "nitro",
			v1.LabelInstanceEncryptionInTransitSupported: "true",
			v1.LabelInstanceCategory:                     "g",
			v1.LabelInstanceCapabilityFlex:               "false",
			v1.LabelInstanceGeneration:                   "4",
			v1.LabelInstanceFamily:                       "g4dn",
			v1.LabelInstanceSize:                         "8xlarge",
			v1.LabelInstanceCPU:                          "32",
			v1.LabelInstanceCPUManufacturer:              "intel",
			v1.LabelInstanceCPUSustainedClockSpeedMhz:    "2500",
			v1.LabelInstanceMemory:                       "131072",
			v1.LabelInstanceEBSBandwidth:                 "9500",
			v1.LabelInstanceNetworkBandwidth:             "50000",
			v1.LabelInstanceGPUName:                      "t4",
			v1.LabelInstanceGPUManufacturer:              "nvidia",
			v1.LabelInstanceGPUCount:                     "1",
			v1.LabelInstanceGPUMemory:                    "16384",
			v1.LabelNvidiaGPUPresent:                     "true",
			v1.LabelInstanceLocalNVME:                    "900",
			// TODO - NVIDIA/GPU instances should not have Neuron/accelerator labels
			v1.LabelInstanceAcceleratorName:         "inferentia2",
			v1.LabelInstanceAcceleratorManufacturer: "aws",
			v1.LabelInstanceAcceleratorCount:        "1",
			v1.LabelTopologyZoneID:                  "tstz1-1a",
			// Deprecated Labels
			corev1.LabelFailureDomainBetaRegion: fake.DefaultRegion,
			corev1.LabelFailureDomainBetaZone:   "test-zone-1a",
			"beta.kubernetes.io/arch":           "amd64",
			"beta.kubernetes.io/os":             "linux",
			corev1.LabelInstanceType:            "g4dn.8xlarge",
			"topology.ebs.csi.aws.com/zone":     "test-zone-1a",
			corev1.LabelWindowsBuild:            v1.Windows2022Build,
		}

		// Ensure that we're exercising all well known labels
		Expect(lo.Keys(nodeSelector)).To(ContainElements(append(karpv1.WellKnownLabels.Difference(sets.New(
			// TODO: add back to test with a preconfigured reserved instance type
			v1.LabelCapacityReservationID,
			v1.LabelCapacityReservationType,
			v1.LabelCapacityReservationInterruptible,
			// Placement group labels are only present when a placement group is configured on the NodeClass
			v1.LabelPlacementGroupID,
			v1.LabelPlacementGroupPartition,
		)).UnsortedList(), lo.Keys(karpv1.NormalizedLabels)...)))

		var pods []*corev1.Pod
		for key, value := range nodeSelector {
			pods = append(pods, coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{key: value}}))
		}
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
		for _, pod := range pods {
			ExpectScheduled(ctx, env.Client, pod)
		}
	})
	It("should support combined instance type labels", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)

		nodeSelector := map[string]string{
			// Well known
			karpv1.NodePoolLabelKey:        nodePool.Name,
			corev1.LabelTopologyRegion:     fake.DefaultRegion,
			corev1.LabelTopologyZone:       "test-zone-1a",
			corev1.LabelInstanceTypeStable: "g4dn.8xlarge",
			corev1.LabelOSStable:           "linux",
			corev1.LabelArchStable:         "amd64",
			karpv1.CapacityTypeLabelKey:    "on-demand",
			// Well Known to AWS
			v1.LabelInstanceTenancy:                      "default",
			v1.LabelInstanceHypervisor:                   "nitro",
			v1.LabelInstanceEncryptionInTransitSupported: "true",
			v1.LabelInstanceCategory:                     "g",
			v1.LabelInstanceCapabilityFlex:               "false",
			v1.LabelInstanceGeneration:                   "4",
			v1.LabelInstanceFamily:                       "g4dn",
			v1.LabelInstanceSize:                         "8xlarge",
			v1.LabelInstanceCPU:                          "32",
			v1.LabelInstanceCPUManufacturer:              "intel",
			v1.LabelInstanceCPUSustainedClockSpeedMhz:    "2500",
			v1.LabelInstanceMemory:                       "131072",
			v1.LabelInstanceEBSBandwidth:                 "9500",
			v1.LabelInstanceNetworkBandwidth:             "50000",
			v1.LabelInstanceGPUName:                      "t4",
			v1.LabelInstanceGPUManufacturer:              "nvidia",
			v1.LabelInstanceGPUCount:                     "1",
			v1.LabelInstanceGPUMemory:                    "16384",
			v1.LabelNvidiaGPUPresent:                     "true",
			v1.LabelInstanceLocalNVME:                    "900",
			v1.LabelTopologyZoneID:                       "tstz1-1a",
			// Deprecated Labels
			corev1.LabelFailureDomainBetaRegion: fake.DefaultRegion,
			corev1.LabelFailureDomainBetaZone:   "test-zone-1a",
			"beta.kubernetes.io/arch":           "amd64",
			"beta.kubernetes.io/os":             "linux",
			corev1.LabelInstanceType:            "g4dn.8xlarge",
			"topology.ebs.csi.aws.com/zone":     "test-zone-1a",
		}

		// Ensure that we're exercising all well known labels except for the accelerator, capacity reservation, and placement group labels
		Expect(lo.Keys(nodeSelector)).To(ContainElements(
			append(
				karpv1.WellKnownLabels.Difference(sets.New(
					v1.LabelCapacityReservationID,
					v1.LabelCapacityReservationType,
					v1.LabelCapacityReservationInterruptible,
					v1.LabelInstanceAcceleratorCount,
					v1.LabelInstanceAcceleratorName,
					v1.LabelInstanceAcceleratorManufacturer,
					v1.LabelPlacementGroupID,
					v1.LabelPlacementGroupPartition,
					corev1.LabelWindowsBuild,
				)).UnsortedList(), lo.Keys(karpv1.NormalizedLabels)...)))

		pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: nodeSelector})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)
	})
	It("should support instance type labels with accelerator", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)

		nodeSelector := map[string]string{
			// Well known
			karpv1.NodePoolLabelKey:        nodePool.Name,
			corev1.LabelTopologyRegion:     fake.DefaultRegion,
			corev1.LabelTopologyZone:       "test-zone-1a",
			corev1.LabelInstanceTypeStable: "inf2.xlarge",
			corev1.LabelOSStable:           "linux",
			corev1.LabelArchStable:         "amd64",
			karpv1.CapacityTypeLabelKey:    "on-demand",
			// Well Known to AWS
			v1.LabelInstanceTenancy:                      "default",
			v1.LabelInstanceHypervisor:                   "nitro",
			v1.LabelInstanceEncryptionInTransitSupported: "true",
			v1.LabelInstanceCategory:                     "inf",
			v1.LabelInstanceCapabilityFlex:               "false",
			v1.LabelInstanceGeneration:                   "2",
			v1.LabelInstanceFamily:                       "inf2",
			v1.LabelInstanceSize:                         "xlarge",
			v1.LabelInstanceCPU:                          "4",
			v1.LabelInstanceCPUSustainedClockSpeedMhz:    "3600",
			v1.LabelInstanceCPUManufacturer:              "amd",
			v1.LabelInstanceMemory:                       "16384",
			v1.LabelInstanceEBSBandwidth:                 "10000",
			v1.LabelInstanceNetworkBandwidth:             "2083",
			v1.LabelInstanceAcceleratorName:              "inferentia2",
			v1.LabelInstanceAcceleratorManufacturer:      "aws",
			v1.LabelInstanceAcceleratorCount:             "1",
			v1.LabelTopologyZoneID:                       "tstz1-1a",
			// Deprecated Labels
			corev1.LabelFailureDomainBetaRegion: fake.DefaultRegion,
			corev1.LabelFailureDomainBetaZone:   "test-zone-1a",
			"beta.kubernetes.io/arch":           "amd64",
			"beta.kubernetes.io/os":             "linux",
			corev1.LabelInstanceType:            "inf2.xlarge",
			"topology.ebs.csi.aws.com/zone":     "test-zone-1a",
		}

		// Ensure that we're exercising all well known labels except for the gpu, nvme, capacity reservation, and placement group labels
		expectedLabels := append(karpv1.WellKnownLabels.Difference(sets.New(
			v1.LabelCapacityReservationID,
			v1.LabelCapacityReservationType,
			v1.LabelCapacityReservationInterruptible,
			v1.LabelInstanceGPUCount,
			v1.LabelInstanceGPUName,
			v1.LabelInstanceGPUManufacturer,
			v1.LabelInstanceGPUMemory,
			v1.LabelNvidiaGPUPresent,
			v1.LabelInstanceLocalNVME,
			v1.LabelPlacementGroupID,
			v1.LabelPlacementGroupPartition,
			corev1.LabelWindowsBuild,
		)).UnsortedList(), lo.Keys(karpv1.NormalizedLabels)...)
		Expect(lo.Keys(nodeSelector)).To(ContainElements(expectedLabels))

		pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: nodeSelector})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)
	})
	It("should advertise nvidia.com/gpu.present on exactly the instance types with NVIDIA GPU capacity", func() {
		instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
		Expect(err).To(BeNil())
		var nvidia, other int
		for _, it := range instanceTypes {
			req := it.Requirements.Get(v1.LabelNvidiaGPUPresent)
			if gpus, ok := it.Capacity[v1.ResourceNVIDIAGPU]; ok && !gpus.IsZero() {
				nvidia++
				Expect(req.Operator()).To(Equal(corev1.NodeSelectorOpIn), it.Name)
				Expect(req.Values()).To(ConsistOf("true"), it.Name)
				continue
			}
			other++
			// Registered as DoesNotExist rather than omitted: Requirements.Get on a missing key returns Exists,
			// which would let a pod requiring the label match an instance type whose node never carries it.
			Expect(req.Operator()).To(Equal(corev1.NodeSelectorOpDoesNotExist), it.Name)
		}
		Expect(nvidia).To(BeNumerically(">", 0))
		Expect(other).To(BeNumerically(">", 0))
	})
	It("should not schedule a pod selecting nvidia.com/gpu.present when no NVIDIA GPU instance type is allowed", func() {
		nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
			Key:      corev1.LabelInstanceTypeStable,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"m5.large"},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{v1.LabelNvidiaGPUPresent: "true"}})
		// The control pod proves the NodePool can launch m5.large, so the GPU pod stays pending because of the label.
		control := coretest.UnschedulablePod()
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod, control)
		ExpectScheduled(ctx, env.Client, control)
		ExpectNotScheduled(ctx, env.Client, pod)
	})
	It("should not launch AWS Pod ENI on a t3", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			NodeSelector: map[string]string{
				corev1.LabelInstanceTypeStable: "t3.large",
			},
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{v1.ResourceAWSPodENI: resource.MustParse("1")},
				Limits:   corev1.ResourceList{v1.ResourceAWSPodENI: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectNotScheduled(ctx, env.Client, pod)
	})
	It("should order the instance types by price and only consider the cheapest ones", func() {
		instances := fake.MakeInstances()
		awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{
			InstanceTypes: fake.MakeInstances(),
		})
		awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{
			InstanceTypeOfferings: fake.MakeInstanceOfferings(instances),
		})
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)
		its, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).To(BeNil())
		// Order all the instances by their price
		// We need some way to deterministically order them if their prices match
		reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodePool.Spec.Template.Spec.Requirements...)
		sort.Slice(its, func(i, j int) bool {
			iPrice := its[i].Offerings.Compatible(reqs).Cheapest().Price
			jPrice := its[j].Offerings.Compatible(reqs).Cheapest().Price
			if iPrice == jPrice {
				return its[i].Name < its[j].Name
			}
			return iPrice < jPrice
		})
		// Expect that the launch template overrides gives the 100 cheapest instance types
		expected := sets.New(lo.Map(its[:100], func(i *corecloudprovider.InstanceType, _ int) string {
			return i.Name
		})...)
		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
		call := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
		Expect(call.LaunchTemplateConfigs).To(HaveLen(1))

		Expect(call.LaunchTemplateConfigs[0].Overrides).To(HaveLen(60))
		for _, override := range call.LaunchTemplateConfigs[0].Overrides {
			Expect(expected.Has(string(override.InstanceType))).To(BeTrue(), fmt.Sprintf("expected %s to exist in set", string(override.InstanceType)))
		}
	})
	It("should order the instance types by price and only consider the spot types that are cheaper than the cheapest on-demand", func() {
		instances := fake.MakeInstances()
		awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{
			InstanceTypes: fake.MakeInstances(),
		})
		awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{
			InstanceTypeOfferings: fake.MakeInstanceOfferings(instances),
		})
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

		nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values: []string{
					karpv1.CapacityTypeSpot,
					karpv1.CapacityTypeOnDemand,
				},
			},
		}
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		awsEnv.EC2API.DescribeSpotPriceHistoryBehavior.Output.Set(generateSpotPricing(cloudProvider, nodePool))
		Expect(awsEnv.PricingProvider.UpdateSpotPricing(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)

		its, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).To(BeNil())
		// Order all the instances by their price
		// We need some way to deterministically order them if their prices match
		reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodePool.Spec.Template.Spec.Requirements...)
		sort.Slice(its, func(i, j int) bool {
			iPrice := its[i].Offerings.Compatible(reqs).Cheapest().Price
			jPrice := its[j].Offerings.Compatible(reqs).Cheapest().Price
			if iPrice == jPrice {
				return its[i].Name < its[j].Name
			}
			return iPrice < jPrice
		})

		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
		call := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
		Expect(call.LaunchTemplateConfigs).To(HaveLen(1))

		// find the cheapest OD price that works
		cheapestODPrice := math.MaxFloat64
		for _, override := range call.LaunchTemplateConfigs[0].Overrides {
			odPrice, ok := awsEnv.PricingProvider.OnDemandPrice(override.InstanceType)
			Expect(ok).To(BeTrue())
			if odPrice < cheapestODPrice {
				cheapestODPrice = odPrice
			}
		}
		// and our spot prices should be cheaper than the OD price
		for _, override := range call.LaunchTemplateConfigs[0].Overrides {
			spotPrice, ok := awsEnv.PricingProvider.SpotPrice(override.InstanceType, *override.AvailabilityZone)
			Expect(ok).To(BeTrue())
			Expect(spotPrice).To(BeNumerically("<", cheapestODPrice))
		}
	})
	It("should not remove expensive metal instanceTypeOptions if any of the requirement with minValues is provided", func() {
		// Construct requirements with minValues for capacityType requirement.
		nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:       karpv1.CapacityTypeLabelKey,
				Operator:  corev1.NodeSelectorOpIn,
				Values:    []string{karpv1.CapacityTypeSpot},
				MinValues: lo.ToPtr(1),
			},
		}

		// Apply requirements and schedule pods.
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		})

		// Check if pods are scheduled and if CreateFleet has the expensive instance-types.
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)
		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
		call := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
		var expensiveInstanceType bool
		for _, ltc := range call.LaunchTemplateConfigs {
			for _, ovr := range ltc.Overrides {
				if strings.Contains(string(ovr.InstanceType), "metal") {
					expensiveInstanceType = true
				}
			}
		}
		Expect(expensiveInstanceType).To(BeTrue())
	})
	It("should de-prioritize metal", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)

		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
		call := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
		for _, ltc := range call.LaunchTemplateConfigs {
			for _, ovr := range ltc.Overrides {
				Expect(strings.Contains(string(ovr.InstanceType), "metal")).To(BeFalse())
			}
		}
	})
	It("should de-prioritize gpu types", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)

		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
		call := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
		for _, ltc := range call.LaunchTemplateConfigs {
			for _, ovr := range ltc.Overrides {
				Expect(strings.HasPrefix(string(ovr.InstanceType), "g")).To(BeFalse())
			}
		}
	})
	It("should launch on metal", func() {
		// add a nodePool requirement for instance type exists to remove our default filter for metal sizes
		nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
			Key:      corev1.LabelInstanceTypeStable,
			Operator: corev1.NodeSelectorOpExists,
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			NodeSelector: map[string]string{
				v1.LabelInstanceSize: "metal",
			},
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)
	})
	It("should launch vpc.amazonaws.com/pod-eni on a compatible instance type", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{v1.ResourceAWSPodENI: resource.MustParse("1")},
				Limits:   corev1.ResourceList{v1.ResourceAWSPodENI: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		node := ExpectScheduled(ctx, env.Client, pod)
		Expect(node.Labels).To(HaveKey(corev1.LabelInstanceTypeStable))
		supportsPodENI := func() bool {
			limits, ok := instancetype.Limits[node.Labels[corev1.LabelInstanceTypeStable]]
			return ok && limits.IsTrunkingCompatible
		}
		Expect(supportsPodENI()).To(Equal(true))
	})
	It("should launch pod in flex instance type", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			NodeSelector: map[string]string{
				v1.LabelInstanceCapabilityFlex: "true",
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		node := ExpectScheduled(ctx, env.Client, pod)
		Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceCapabilityFlex, "true"))
		Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, MatchRegexp(".*flex.*")))
	})
	It("should not launch pod when flex instances are disallowed", func() {
		nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
			Key:      v1.LabelInstanceCapabilityFlex,
			Operator: corev1.NodeSelectorOpNotIn,
			Values:   []string{"true"},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			NodeSelector: map[string]string{
				v1.LabelInstanceCapabilityFlex: "true",
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectNotScheduled(ctx, env.Client, pod)
	})
	It("should launch pod in non-flex instances", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			NodeSelector: map[string]string{
				v1.LabelInstanceCapabilityFlex: "false",
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		node := ExpectScheduled(ctx, env.Client, pod)
		Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceCapabilityFlex, "false"))
		Expect(node.Labels).ToNot(HaveKeyWithValue(corev1.LabelInstanceTypeStable, MatchRegexp("^.*flex.*")))
	})
	It("should launch vpc.amazonaws.com/PrivateIPv4Address on a compatible instance type", func() {
		nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{v1.ResourcePrivateIPv4Address: resource.MustParse("1")},
				Limits:   corev1.ResourceList{v1.ResourcePrivateIPv4Address: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		node := ExpectScheduled(ctx, env.Client, pod)
		Expect(node.Labels).To(HaveKey(corev1.LabelInstanceTypeStable))
		limits, ok := instancetype.Limits[node.Labels[corev1.LabelInstanceTypeStable]]
		Expect(ok).To(BeTrue())
		Expect(limits.IPv4PerInterface).ToNot(BeZero())
	})
	It("should not launch instance type for vpc.amazonaws.com/PrivateIPv4Address if VPC resource controller doesn't advertise it", func() {
		// Create a "test" instance type that has PrivateIPv4Addresses but isn't advertised in the VPC limits config
		awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{
			InstanceTypes: []ec2types.InstanceTypeInfo{
				{
					InstanceType: "test",
					ProcessorInfo: &ec2types.ProcessorInfo{
						SupportedArchitectures: []ec2types.ArchitectureType{ec2types.ArchitectureTypeX8664},
					},
					VCpuInfo: &ec2types.VCpuInfo{
						DefaultCores: aws.Int32(1),
						DefaultVCpus: aws.Int32(2),
					},
					MemoryInfo: &ec2types.MemoryInfo{
						SizeInMiB: aws.Int64(8192),
					},
					NetworkInfo: &ec2types.NetworkInfo{
						Ipv4AddressesPerInterface: aws.Int32(10),
						DefaultNetworkCardIndex:   aws.Int32(0),
						NetworkCards: []ec2types.NetworkCardInfo{{
							NetworkCardIndex:         lo.ToPtr(int32(0)),
							MaximumNetworkInterfaces: aws.Int32(3),
						}},
					},
					SupportedUsageClasses: fake.DefaultSupportedUsageClasses,
				},
			},
		})
		awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{
			InstanceTypeOfferings: []ec2types.InstanceTypeOffering{
				{
					InstanceType: "test",
					Location:     aws.String("test-zone-1a"),
				},
			},
		})
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

		nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
			Key:      corev1.LabelInstanceTypeStable,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{"test"},
		})
		nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{v1.ResourcePrivateIPv4Address: resource.MustParse("1")},
				Limits:   corev1.ResourceList{v1.ResourcePrivateIPv4Address: resource.MustParse("1")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectNotScheduled(ctx, env.Client, pod)
	})
	It("should launch instances for nvidia.com/gpu resource requests", func() {
		nodeNames := sets.New[string]()
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pods := []*corev1.Pod{
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("5")},
					Limits:   corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("5")},
				},
			}),
			// Should pack onto same instance
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("2")},
					Limits:   corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("2")},
				},
			}),
			// Should pack onto a separate instance
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("5")},
					Limits:   corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("5")},
				},
			}),
		}
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
		for _, pod := range pods {
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "p5.48xlarge"))
			nodeNames.Insert(node.Name)
		}
		Expect(nodeNames.Len()).To(Equal(2))
	})
	It("should launch instances for aws.amazon.com/neuron resource requests", func() {
		nodeNames := sets.New[string]()
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pods := []*corev1.Pod{
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("2")},
					Limits:   corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("2")},
				},
			}),
			// Should pack onto same instance
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("2")},
					Limits:   corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("2")},
				},
			}),
			// Should pack onto a separate instance
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("4")},
					Limits:   corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("4")},
				},
			}),
		}
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
		for _, pod := range pods {
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "inf2.24xlarge"))
			nodeNames.Insert(node.Name)
		}
		Expect(nodeNames.Len()).To(Equal(2))
	})
	It("should launch trn1 instances for aws.amazon.com/neuron resource requests", func() {
		nodeNames := sets.New[string]()
		nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"trn1.2xlarge"},
			},
		}
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pods := []*corev1.Pod{
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("1")},
					Limits:   corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("1")},
				},
			}),
		}
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
		for _, pod := range pods {
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "trn1.2xlarge"))
			nodeNames.Insert(node.Name)
		}
		Expect(nodeNames.Len()).To(Equal(1))
	})
	It("should launch inf2 instances for aws.amazon.com/neuroncore resource requests", func() {
		nodeNames := sets.New[string]()
		nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{

				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"inf2.xlarge"},
			},
		}
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pods := []*corev1.Pod{
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceAWSNeuronCore: resource.MustParse("2")},
					Limits:   corev1.ResourceList{v1.ResourceAWSNeuronCore: resource.MustParse("2")},
				},
			}),
		}
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
		for _, pod := range pods {
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "inf2.xlarge"))
			nodeNames.Insert(node.Name)
		}
		Expect(nodeNames.Len()).To(Equal(1))
	})
	It("should launch instances for vpc.amazonaws.com/efa resource requests", func() {
		nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"p5.48xlarge"},
			},
		}
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pods := []*corev1.Pod{
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceEFA: resource.MustParse("1")},
					Limits:   corev1.ResourceList{v1.ResourceEFA: resource.MustParse("1")},
				},
			}),
			coretest.UnschedulablePod(coretest.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceEFA: resource.MustParse("2")},
					Limits:   corev1.ResourceList{v1.ResourceEFA: resource.MustParse("2")},
				},
			}),
		}
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
		nodes := sets.New[string]()
		for _, pod := range pods {
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "p5.48xlarge"))
			nodes.Insert(node.Name)
		}
		Expect(nodes.Len()).To(Equal(1))
	})
	It("should not launch instances w/ instance storage for ephemeral storage resource requests when exceeding blockDeviceMapping", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("5000Gi")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectNotScheduled(ctx, env.Client, pod)
	})
	It("should launch instances w/ instance storage for ephemeral storage resource requests when disks are mounted for ephemeral-storage", func() {
		nodeClass.Spec.InstanceStorePolicy = lo.ToPtr(v1.InstanceStorePolicyRAID0)
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("5000Gi")},
			},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		node := ExpectScheduled(ctx, env.Client, pod)
		Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("m6idn.32xlarge"))
		Expect(*node.Status.Capacity.StorageEphemeral()).To(Equal(resource.MustParse("7600G")))
	})
	It("should not set pods to 110 if using ENI-based pod density", func() {
		instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
		Expect(err).To(BeNil())
		kc := &v1.ParsedKubeletConfig{}
		nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
		for _, info := range instanceInfo.InstanceTypes {
			it := instancetype.NewInstanceType(ctx,
				info,
				fake.DefaultRegion,
				nil,
				nil,
				nodeClass.Spec.BlockDeviceMappings,
				nodeClass.Spec.InstanceStorePolicy,
				nil,
				maxPodsOf(kc),
				kc.PodsPerCore,
				kc.KubeReserved,
				kc.SystemReserved,
				kc.EvictionHard,
				kc.EvictionSoft,
				nodeClass.AMIFamily(),
				nil,
			)
			Expect(it.Capacity.Pods().Value()).ToNot(BeNumerically("==", 110))
		}
	})
	It("should set pods to 110 if AMI Family doesn't support", func() {
		instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
		Expect(err).To(BeNil())
		kc := &v1.ParsedKubeletConfig{}
		nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
		for _, info := range instanceInfo.InstanceTypes {
			it := instancetype.NewInstanceType(ctx,
				info,
				fake.DefaultRegion,
				nil,
				nil,
				windowsNodeClass.Spec.BlockDeviceMappings,
				windowsNodeClass.Spec.InstanceStorePolicy,
				nil,
				maxPodsOf(kc),
				kc.PodsPerCore,
				kc.KubeReserved,
				kc.SystemReserved,
				kc.EvictionHard,
				kc.EvictionSoft,
				windowsNodeClass.AMIFamily(),
				nil,
			)
			Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 110))
		}
	})
	Context("Cache", func() {
		newCountingProvider := func() (*instancetype.DefaultProvider, *countingResolver) {
			resolver := &countingResolver{Resolver: instancetype.NewDefaultResolver(fake.DefaultRegion, awsEnv.CELEnvironment)}
			provider := instancetype.NewDefaultProvider(
				cache.New(awscache.InstanceTypesZonesAndOfferingsTTL, awscache.DefaultCleanupInterval),
				awsEnv.OfferingCache,
				awsEnv.DiscoveredCapacityCache,
				awsEnv.EC2API,
				awsEnv.SubnetProvider,
				awsEnv.PricingProvider,
				awsEnv.CapacityReservationProvider,
				awsEnv.PlacementGroupProvider,
				awsEnv.UnavailableOfferingsCache,
				resolver,
				awsEnv.ZonalShiftProvider,
				env.Client,
				awsEnv.CELEnvironment,
			)
			Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(provider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
			return provider, resolver
		}
		It("should build instance types once when concurrent callers miss the cache", func() {
			// Baseline: the number of Resolve calls for a single build
			baseline, baselineResolver := newCountingProvider()
			_, err := baseline.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			resolvesPerBuild := baselineResolver.calls.Load()
			Expect(resolvesPerBuild).To(BeNumerically(">", 0))

			provider, resolver := newCountingProvider()
			const callers = 50
			results := make([][]*corecloudprovider.InstanceType, callers)
			errs := make([]error, callers)
			start := make(chan struct{})
			wg := sync.WaitGroup{}
			for i := range callers {
				wg.Add(1)
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					<-start
					results[i], errs[i] = provider.List(ctx, nodeClass)
				}()
			}
			close(start)
			wg.Wait()
			for i := range callers {
				Expect(errs[i]).ToNot(HaveOccurred())
				Expect(results[i]).To(HaveLen(len(results[0])))
			}
			Expect(resolver.calls.Load()).To(Equal(resolvesPerBuild))
		})
	})
	Context("Additional On-Demand Class Capacity Types", func() {
		const onDemandAlt = "on-demand-alt"
		BeforeEach(func() {
			Expect(corecloudprovider.SetCapacityTypeClassResolver(corecloudprovider.DefaultCapacityTypeClasses.With(corecloudprovider.CapacityTypeClasses{
				onDemandAlt: corecloudprovider.CapacityTypeClassOnDemand,
			}))).To(Succeed())
			DeferCleanup(coretest.ResetCapacityTypeClasses)
		})
		It("should allow the capacity type on instance types that support on-demand", func() {
			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())
			Expect(len(instanceTypes)).To(BeNumerically(">", 0))
			for _, it := range instanceTypes {
				ct := it.Requirements.Get(karpv1.CapacityTypeLabelKey)
				Expect(ct.Has(onDemandAlt)).To(Equal(ct.Has(karpv1.CapacityTypeOnDemand)), it.Name)
			}
		})
		It("should leave the capacity type's offerings to additional resolvers", func() {
			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())
			for _, it := range instanceTypes {
				Expect(lo.Filter(it.Offerings, func(o *corecloudprovider.Offering, _ int) bool { return o.CapacityType() == onDemandAlt })).To(BeEmpty(), it.Name)
			}
		})
		It("should not allow the capacity type unless it's registered", func() {
			coretest.ResetCapacityTypeClasses()
			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())
			for _, it := range instanceTypes {
				Expect(it.Requirements.Get(karpv1.CapacityTypeLabelKey).Has(onDemandAlt)).To(BeFalse(), it.Name)
			}
		})
	})
	Context("Metrics", func() {
		It("should expose vcpu metrics for instance types", func() {
			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())
			Expect(len(instanceTypes)).To(BeNumerically(">", 0))
			for _, it := range instanceTypes {
				metric, ok := FindMetricWithLabelValues("karpenter_cloudprovider_instance_type_cpu_cores", map[string]string{
					"instance_type": it.Name,
				})
				Expect(ok).To(BeTrue())
				Expect(metric).To(Not(BeNil()))
				value := metric.GetGauge().Value
				Expect(aws.ToFloat64(value)).To(BeNumerically(">", 0))
			}
		})
		It("should expose memory metrics for instance types", func() {
			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())
			Expect(len(instanceTypes)).To(BeNumerically(">", 0))
			for _, it := range instanceTypes {
				metric, ok := FindMetricWithLabelValues("karpenter_cloudprovider_instance_type_memory_bytes", map[string]string{
					"instance_type": it.Name,
				})
				Expect(ok).To(BeTrue())
				Expect(metric).To(Not(BeNil()))
				value := metric.GetGauge().Value
				Expect(aws.ToFloat64(value)).To(BeNumerically(">", 0))
			}
		})
	})
	It("should launch instances in local zones", func() {
		nodeClass.Status.Subnets = []v1.Subnet{
			{
				ID:   "subnet-test1",
				Zone: "test-zone-1a-local",
			},
		}
		ExpectApplied(ctx, env.Client, nodePool, nodeClass)
		pod := coretest.UnschedulablePod(coretest.PodOptions{
			NodeRequirements: []corev1.NodeSelectorRequirement{{
				Key:      corev1.LabelTopologyZone,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"test-zone-1a-local"},
			}},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		ExpectScheduled(ctx, env.Client, pod)
	})
	Context("Overhead", func() {
		var info ec2types.InstanceTypeInfo
		BeforeEach(func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				ClusterName: lo.ToPtr("karpenter-cluster"),
			}))

			var ok bool
			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			info, ok = lo.Find(instanceInfo.InstanceTypes, func(i ec2types.InstanceTypeInfo) bool {
				return i.InstanceType == "m5.xlarge"
			})
			Expect(ok).To(BeTrue())
		})
		Context("System Reserved Resources", func() {
			It("should use defaults when no kubelet is specified", func() {
				kc := &v1.ParsedKubeletConfig{}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				Expect(it.Overhead.SystemReserved.Cpu().String()).To(Equal("0"))
				Expect(it.Overhead.SystemReserved.Memory().String()).To(Equal("0"))
				Expect(it.Overhead.SystemReserved.StorageEphemeral().String()).To(Equal("0"))
			})
			It("should override system reserved cpus when specified", func() {
				kc := &v1.ParsedKubeletConfig{
					SystemReserved: map[string]string{
						string(corev1.ResourceCPU):              "2",
						string(corev1.ResourceMemory):           "20Gi",
						string(corev1.ResourceEphemeralStorage): "10Gi",
					},
				}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				Expect(it.Overhead.SystemReserved.Cpu().String()).To(Equal("2"))
				Expect(it.Overhead.SystemReserved.Memory().String()).To(Equal("20Gi"))
				Expect(it.Overhead.SystemReserved.StorageEphemeral().String()).To(Equal("10Gi"))
			})
		})
		Context("Kube Reserved Resources", func() {
			It("should use defaults when no kubelet is specified", func() {
				kc := &v1.ParsedKubeletConfig{}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				Expect(it.Overhead.KubeReserved.Cpu().String()).To(Equal("80m"))
				Expect(it.Overhead.KubeReserved.Memory().String()).To(Equal("893Mi"))
				Expect(it.Overhead.KubeReserved.StorageEphemeral().String()).To(Equal("1Gi"))
			})
			It("should override kube reserved when specified", func() {
				kc := &v1.ParsedKubeletConfig{
					SystemReserved: map[string]string{
						string(corev1.ResourceCPU):              "1",
						string(corev1.ResourceMemory):           "20Gi",
						string(corev1.ResourceEphemeralStorage): "1Gi",
					},
					KubeReserved: map[string]string{
						string(corev1.ResourceCPU):              "2",
						string(corev1.ResourceMemory):           "10Gi",
						string(corev1.ResourceEphemeralStorage): "2Gi",
					},
				}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				Expect(it.Overhead.KubeReserved.Cpu().String()).To(Equal("2"))
				Expect(it.Overhead.KubeReserved.Memory().String()).To(Equal("10Gi"))
				Expect(it.Overhead.KubeReserved.StorageEphemeral().String()).To(Equal("2Gi"))
			})
		})
		Context("Eviction Thresholds", func() {
			BeforeEach(func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
					VMMemoryOverheadPercent: lo.ToPtr[float64](0),
				}))
			})
			Context("Eviction Hard", func() {
				It("should override eviction threshold when specified as a quantity", func() {
					kc := &v1.ParsedKubeletConfig{
						SystemReserved: map[string]string{
							string(corev1.ResourceMemory): "20Gi",
						},
						KubeReserved: map[string]string{
							string(corev1.ResourceMemory): "10Gi",
						},
						EvictionHard: map[string]string{
							instancetype.MemoryAvailable: "500Mi",
						},
					}
					nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("500Mi"))
				})
				It("should override eviction threshold when specified as a percentage value", func() {
					kc := &v1.ParsedKubeletConfig{
						SystemReserved: map[string]string{
							string(corev1.ResourceMemory): "20Gi",
						},
						KubeReserved: map[string]string{
							string(corev1.ResourceMemory): "10Gi",
						},
						EvictionHard: map[string]string{
							instancetype.MemoryAvailable: "10%",
						},
					}
					nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Overhead.EvictionThreshold.Memory().Value()).To(BeNumerically("~", float64(it.Capacity.Memory().Value())*0.1, 10))
				})
				It("should consider the eviction threshold disabled when specified as 100%", func() {
					kc := &v1.ParsedKubeletConfig{
						SystemReserved: map[string]string{
							string(corev1.ResourceMemory): "20Gi",
						},
						KubeReserved: map[string]string{
							string(corev1.ResourceMemory): "10Gi",
						},
						EvictionHard: map[string]string{
							instancetype.MemoryAvailable: "100%",
						},
					}
					nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("0"))
				})
				It("should used default eviction threshold for memory when evictionHard not specified", func() {
					kc := &v1.ParsedKubeletConfig{
						SystemReserved: map[string]string{
							string(corev1.ResourceMemory): "20Gi",
						},
						KubeReserved: map[string]string{
							string(corev1.ResourceMemory): "10Gi",
						},
						EvictionSoft: map[string]string{
							instancetype.MemoryAvailable: "50Mi",
						},
					}
					nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("100Mi"))
				})
			})
			DescribeTable("should resolve every eviction threshold form that validation accepts",
				func(value string, expected func(capacity float64) float64) {
					nodeClass.Spec.Kubelet = v1.KubeletConfiguration{
						"evictionHard": v1.JSONValue(map[string]string{instancetype.MemoryAvailable: value, instancetype.NodeFSAvailable: value}),
					}
					Expect(v1.ValidateKubeletConfig(nodeClass.Spec.Kubelet)).To(BeEmpty())
					it, err := awsEnv.InstanceTypesProvider.Get(ctx, nodeClass, "m5.large")
					Expect(err).ToNot(HaveOccurred())
					for _, name := range []corev1.ResourceName{corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
						Expect(it.Overhead.EvictionThreshold.Name(name, resource.BinarySI).AsApproximateFloat64()).To(
							BeNumerically("~", expected(it.Capacity.Name(name, resource.BinarySI).AsApproximateFloat64()), 1), string(name))
					}
				},
				Entry("percentage", "5%", func(capacity float64) float64 { return capacity * 0.05 }),
				Entry("fractional percentage", ".5%", func(capacity float64) float64 { return capacity * 0.005 }),
				Entry("signed percentage", "+5%", func(capacity float64) float64 { return capacity * 0.05 }),
				Entry("negative zero percentage", "-0%", func(float64) float64 { return 0 }),
				Entry("exponent percentage", "1e1%", func(capacity float64) float64 { return capacity * 0.1 }),
				Entry("very small percentage", "1e-300%", func(float64) float64 { return 1 }),
				Entry("hexadecimal percentage", "0x1p-2%", func(capacity float64) float64 { return capacity * 0.0025 }),
				Entry("disabled threshold", "100%", func(float64) float64 { return 0 }),
				Entry("quantity", "500Mi", func(float64) float64 { return 500 * 1024 * 1024 }),
				Entry("exponent quantity", "1e9", func(float64) float64 { return 1e9 }),
			)
			DescribeTable("should use the default thresholds when evictionHard has a value that validation rejects",
				func(value string) {
					expected, err := awsEnv.InstanceTypesProvider.Get(ctx, nodeClass, "m5.large")
					Expect(err).ToNot(HaveOccurred())

					nodeClass.Spec.Kubelet = v1.KubeletConfiguration{
						"evictionHard": v1.JSONValue(map[string]string{instancetype.MemoryAvailable: value, instancetype.NodeFSAvailable: value}),
					}
					Expect(v1.ValidateKubeletConfig(nodeClass.Spec.Kubelet)).ToNot(BeEmpty())
					it, err := awsEnv.InstanceTypesProvider.Get(ctx, nodeClass, "m5.large")
					Expect(err).ToNot(HaveOccurred())
					Expect(it.Overhead.EvictionThreshold).To(BeComparableTo(expected.Overhead.EvictionThreshold))
				},
				Entry("NaN percentage", "NaN%"),
				Entry("infinite percentage", "Inf%"),
				Entry("percentage that overflows", "1e308%"),
				Entry("percentage above 100", "150%"),
				Entry("negative percentage", "-5%"),
				Entry("negative quantity", "-1Gi"),
				Entry("percentage that isn't a number", "lots%"),
				Entry("quantity that doesn't parse", "lots"),
				Entry("empty", ""),
			)
			Context("Eviction Soft", func() {
				It("should use default threshold when only evictionSoft is specified", func() {
					kc := &v1.ParsedKubeletConfig{
						SystemReserved: map[string]string{
							string(corev1.ResourceMemory): "20Gi",
						},
						KubeReserved: map[string]string{
							string(corev1.ResourceMemory): "10Gi",
						},
						EvictionSoft: map[string]string{
							instancetype.MemoryAvailable: "500Mi",
						},
					}
					nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("100Mi"))
				})
				It("should use evictionHard percentage and ignore evictionSoft percentage", func() {
					kc := &v1.ParsedKubeletConfig{
						SystemReserved: map[string]string{
							string(corev1.ResourceMemory): "20Gi",
						},
						KubeReserved: map[string]string{
							string(corev1.ResourceMemory): "10Gi",
						},
						EvictionHard: map[string]string{
							instancetype.MemoryAvailable: "5%",
						},
						EvictionSoft: map[string]string{
							instancetype.MemoryAvailable: "10%",
						},
					}
					nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Overhead.EvictionThreshold.Memory().Value()).To(BeNumerically("~", float64(it.Capacity.Memory().Value())*0.05, 10))
				})
				It("should use default threshold when evictionSoft is 100% (ignored)", func() {
					kc := &v1.ParsedKubeletConfig{
						SystemReserved: map[string]string{
							string(corev1.ResourceMemory): "20Gi",
						},
						KubeReserved: map[string]string{
							string(corev1.ResourceMemory): "10Gi",
						},
						EvictionSoft: map[string]string{
							instancetype.MemoryAvailable: "100%",
						},
					}
					nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("100Mi"))
				})
				It("should ignore eviction threshold when using Bottlerocket AMI", func() {
					nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}
					kc := &v1.ParsedKubeletConfig{
						SystemReserved: map[string]string{
							string(corev1.ResourceMemory): "20Gi",
						},
						KubeReserved: map[string]string{
							string(corev1.ResourceMemory): "10Gi",
						},
						EvictionHard: map[string]string{
							instancetype.MemoryAvailable: "1Gi",
						},
						EvictionSoft: map[string]string{
							instancetype.MemoryAvailable: "10Gi",
						},
					}
					nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("1Gi"))
				})
			})
			It("should take the default eviction threshold when none is specified", func() {
				kc := &v1.ParsedKubeletConfig{}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				Expect(it.Overhead.EvictionThreshold.Cpu().String()).To(Equal("0"))
				Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("100Mi"))
				Expect(it.Overhead.EvictionThreshold.StorageEphemeral().AsApproximateFloat64()).To(BeNumerically("~", resources.Quantity("2Gi").AsApproximateFloat64()))
			})
			It("should use only evictionHard for overhead, ignoring evictionSoft", func() {
				kc := &v1.ParsedKubeletConfig{
					SystemReserved: map[string]string{
						string(corev1.ResourceMemory): "20Gi",
					},
					KubeReserved: map[string]string{
						string(corev1.ResourceMemory): "10Gi",
					},
					EvictionSoft: map[string]string{
						instancetype.MemoryAvailable: "3Gi",
					},
					EvictionHard: map[string]string{
						instancetype.MemoryAvailable: "1Gi",
					},
				}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				// Should use evictionHard (1Gi), not evictionSoft (3Gi)
				Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("1Gi"))
			})
			It("should use only evictionHard percentage for overhead, ignoring evictionSoft", func() {
				kc := &v1.ParsedKubeletConfig{
					SystemReserved: map[string]string{
						string(corev1.ResourceMemory): "20Gi",
					},
					KubeReserved: map[string]string{
						string(corev1.ResourceMemory): "10Gi",
					},
					EvictionSoft: map[string]string{
						instancetype.MemoryAvailable: "2%",
					},
					EvictionHard: map[string]string{
						instancetype.MemoryAvailable: "5%",
					},
				}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				// Should use evictionHard (5%), not evictionSoft (2%)
				Expect(it.Overhead.EvictionThreshold.Memory().Value()).To(BeNumerically("~", float64(it.Capacity.Memory().Value())*0.05, 10))
			})
			It("should use only evictionHard value with mixed percentage/value types", func() {
				kc := &v1.ParsedKubeletConfig{
					SystemReserved: map[string]string{
						string(corev1.ResourceMemory): "20Gi",
					},
					KubeReserved: map[string]string{
						string(corev1.ResourceMemory): "10Gi",
					},
					EvictionSoft: map[string]string{
						instancetype.MemoryAvailable: "10%",
					},
					EvictionHard: map[string]string{
						instancetype.MemoryAvailable: "1Gi",
					},
				}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				// Should use evictionHard (1Gi), not evictionSoft (10%)
				Expect(it.Overhead.EvictionThreshold.Memory().String()).To(Equal("1Gi"))
			})
		})
		It("should default max pods based off of network interfaces", func() {
			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			kc := &v1.ParsedKubeletConfig{}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
			for _, info := range instanceInfo.InstanceTypes {
				if info.InstanceType == "t3.large" {
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 35))
				}
				if info.InstanceType == "m6idn.32xlarge" {
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 394))
				}
			}
		})
		It("should set max-pods to user-defined value if specified", func() {
			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			kc := &v1.ParsedKubeletConfig{
				MaxPods: lo.ToPtr(intstr.FromInt32(10)),
			}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
			for _, info := range instanceInfo.InstanceTypes {
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 10))
			}
		})
		DescribeTable(
			"should set max-pods to user-defined value if specified",
			func(alias string, family string, maxPods int, memory string) {
				instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
				Expect(err).To(BeNil())
				t3Large, ok := lo.Find(instanceInfo.InstanceTypes, func(info ec2types.InstanceTypeInfo) bool {
					return info.InstanceType == "t3.large"
				})
				Expect(ok).To(Equal(true))

				nodeClass.Spec.AMIFamily = lo.ToPtr(family)
				nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
				kc := &v1.ParsedKubeletConfig{
					MaxPods: lo.ToPtr(intstr.FromInt32(10)),
				}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
				it := instancetype.NewInstanceType(ctx,
					t3Large,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				// t3.large
				// maxInterfaces = 3
				// maxIPv4PerInterface = 12
				// reservedENIs = 1
				Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", maxPods))
				// 11 * pods + 255
				Expect(it.Overhead.KubeReserved.Memory().String()).To(Equal(memory))
			},
			Entry("al2 (latest)", "al2@latest", v1.AMIFamilyAL2, 10, "640Mi"),                            // 11 * 35 + 255
			Entry("al2023 (latest)", "al2023@latest", v1.AMIFamilyAL2023, 10, "640Mi"),                   // 11 * 35 + 255
			Entry("bottlerocket (latest)", "bottlerocket@latest", v1.AMIFamilyBottlerocket, 10, "365Mi"), // 11 * 10 + 255
			Entry("windows2019 (latest)", "windows2019@latest", v1.AMIFamilyWindows2019, 10, "365Mi"),    // 11 * 10 + 255
			Entry("windows2022 (latest)", "windows2022@latest", v1.AMIFamilyWindows2022, 10, "365Mi"),    // 11 * 10 + 255
			Entry("windows2025 (latest)", "windows2025@latest", v1.AMIFamilyWindows2025, 10, "365Mi"),    // 11 * 10 + 255
			Entry("custom", fake.ImageID(), v1.AMIFamilyCustom, 10, "640Mi"),                             // 11 * 35 + 255
		)
		It("should override max-pods value", func() {
			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			kc := &v1.ParsedKubeletConfig{
				MaxPods: lo.ToPtr(intstr.FromInt32(10)),
			}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
			for _, info := range instanceInfo.InstanceTypes {
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 10))
			}
		})
		DescribeTable(
			"should reserve ENIs when aws.reservedENIs is set and use it in max-pods calculation",
			func(alias string, family string, maxPods int, memory string) {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
					ReservedENIs: lo.ToPtr(1),
				}))
				instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
				Expect(err).To(BeNil())
				t3Large, ok := lo.Find(instanceInfo.InstanceTypes, func(info ec2types.InstanceTypeInfo) bool {
					return info.InstanceType == "t3.large"
				})
				Expect(ok).To(Equal(true))

				nodeClass.Spec.AMIFamily = lo.ToPtr(family)
				nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
				kc := &v1.ParsedKubeletConfig{}
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)

				it := instancetype.NewInstanceType(ctx,
					t3Large,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				// t3.large
				// maxInterfaces = 3
				// maxIPv4PerInterface = 12
				// reservedENIs = 1
				Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", maxPods))
				// 11 * pods + 255
				Expect(it.Overhead.KubeReserved.Memory().String()).To(Equal(memory))
			},
			Entry("al2 (latest)", "al2@latest", v1.AMIFamilyAL2, 24, "640Mi"),                            // 11 * 35 + 255
			Entry("al2023 (latest)", "al2023@latest", v1.AMIFamilyAL2023, 24, "640Mi"),                   // 11 * 35 + 255
			Entry("bottlerocket (latest)", "bottlerocket@latest", v1.AMIFamilyBottlerocket, 24, "519Mi"), // 11 * 24 + 255
			Entry("windows2019 (latest)", "windows2019@latest", v1.AMIFamilyWindows2019, 110, "1465Mi"),  // 11 * 110 + 255
			Entry("windows2022 (latest)", "windows2022@latest", v1.AMIFamilyWindows2022, 110, "1465Mi"),  // 11 * 110 + 255
			Entry("windows2025 (latest)", "windows2025@latest", v1.AMIFamilyWindows2025, 110, "1465Mi"),  // 11 * 110 + 255
			Entry("custom", fake.ImageID(), v1.AMIFamilyCustom, 24, "640Mi"),                             // 11 * 35 + 255
		)
		It("should reserve ENIs when aws.reservedENIs is set and not go below 0 ENIs in max-pods calculation", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				ReservedENIs: lo.ToPtr(1_000_000),
			}))

			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			t3Large, ok := lo.Find(instanceInfo.InstanceTypes, func(info ec2types.InstanceTypeInfo) bool {
				return info.InstanceType == "t3.large"
			})
			Expect(ok).To(Equal(true))
			kc := &v1.ParsedKubeletConfig{}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
			it := instancetype.NewInstanceType(ctx,
				t3Large,
				fake.DefaultRegion,
				nil,
				nil,
				nodeClass.Spec.BlockDeviceMappings,
				nodeClass.Spec.InstanceStorePolicy,
				nil,
				maxPodsOf(kc),
				kc.PodsPerCore,
				kc.KubeReserved,
				kc.SystemReserved,
				kc.EvictionHard,
				kc.EvictionSoft,
				nodeClass.AMIFamily(),
				nil,
			)
			// t3.large
			// maxInterfaces = 3
			// maxIPv4PerInterface = 12
			// reservedENIs = 1,000,000
			// max(3 - 1,000,000, 0) * (12 - 1) + 2 = 2
			// if max-pods is 2, we output 0
			maxPods := 0
			Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", maxPods))
		})
		It("should override pods-per-core value", func() {
			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			kc := &v1.ParsedKubeletConfig{
				PodsPerCore: lo.ToPtr(int32(1)),
			}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
			for _, info := range instanceInfo.InstanceTypes {
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				eniLimitedPods := instancetype.ENILimitedPods(ctx, info, 0, nil).Value()
				expectedPods := lo.Min([]int64{int64(lo.FromPtr(info.VCpuInfo.DefaultVCpus)), eniLimitedPods})
				Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", expectedPods))
			}
		})
		It("should take the minimum of pods-per-core and max-pods", func() {
			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			kc := &v1.ParsedKubeletConfig{
				PodsPerCore: lo.ToPtr(int32(4)),
				MaxPods:     lo.ToPtr(intstr.FromInt32(20)),
			}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
			for _, info := range instanceInfo.InstanceTypes {
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", lo.Min([]int32{20, lo.FromPtr(info.VCpuInfo.DefaultVCpus) * 4})))
			}
		})
		It("should ignore pods-per-core when using Bottlerocket AMI", func() {
			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}
			kc := &v1.ParsedKubeletConfig{
				PodsPerCore: lo.ToPtr(int32(1)),
			}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
			for _, info := range instanceInfo.InstanceTypes {
				it := instancetype.NewInstanceType(ctx,
					info,
					fake.DefaultRegion,
					nil,
					nil,
					nodeClass.Spec.BlockDeviceMappings,
					nodeClass.Spec.InstanceStorePolicy,
					nil,
					maxPodsOf(kc),
					kc.PodsPerCore,
					kc.KubeReserved,
					kc.SystemReserved,
					kc.EvictionHard,
					kc.EvictionSoft,
					nodeClass.AMIFamily(),
					nil,
				)
				limitedPods := instancetype.ENILimitedPods(ctx, info, 0, nil)
				Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", limitedPods.Value()))
			}
		})
		It("should take limited pod density to be the default pods number when pods-per-core is 0", func() {
			instanceInfo, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).To(BeNil())
			kc := &v1.ParsedKubeletConfig{
				PodsPerCore: lo.ToPtr(int32(0)),
			}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(kc)
			for _, info := range instanceInfo.InstanceTypes {
				if info.InstanceType == "t3.large" {
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 35))
				}
				if info.InstanceType == "m6idn.32xlarge" {
					it := instancetype.NewInstanceType(ctx,
						info,
						fake.DefaultRegion,
						nil,
						nil,
						nodeClass.Spec.BlockDeviceMappings,
						nodeClass.Spec.InstanceStorePolicy,
						nil,
						maxPodsOf(kc),
						kc.PodsPerCore,
						kc.KubeReserved,
						kc.SystemReserved,
						kc.EvictionHard,
						kc.EvictionSoft,
						nodeClass.AMIFamily(),
						nil,
					)
					Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 394))
				}
			}
		})
		It("shouldn't report more resources than are actually available on instances", func() {
			awsEnv.EC2API.DescribeSubnetsBehavior.Output.Set(&ec2.DescribeSubnetsOutput{
				Subnets: []ec2types.Subnet{
					{
						AvailabilityZone: aws.String("us-west-2a"),
						SubnetId:         aws.String("subnet-12345"),
					},
				},
			})
			awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{
				InstanceTypeOfferings: []ec2types.InstanceTypeOffering{
					{
						InstanceType: "t4g.small",
						Location:     aws.String("us-west-2a"),
					},
					{
						InstanceType: "t4g.medium",
						Location:     aws.String("us-west-2a"),
					},
					{
						InstanceType: "t4g.xlarge",
						Location:     aws.String("us-west-2a"),
					},
					{
						InstanceType: "m5.large",
						Location:     aws.String("us-west-2a"),
					},
				},
			})
			awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{
				InstanceTypes: []ec2types.InstanceTypeInfo{
					{InstanceType: "t4g.small"},
					{InstanceType: "t4g.medium"},
					{InstanceType: "t4g.xlarge"},
					{InstanceType: "m5.large"},
				},
			})

			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			its, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).To(BeNil())

			instanceTypes := map[string]*corecloudprovider.InstanceType{}
			for _, it := range its {
				instanceTypes[it.Name] = it
			}

			for _, tc := range []struct {
				InstanceType string
				// Actual allocatable values as reported by the node from kubelet. You find these
				// by launching the node and inspecting the node status allocatable.
				Memory resource.Quantity
				CPU    resource.Quantity
			}{
				{
					InstanceType: "t4g.small",
					Memory:       resource.MustParse("1408312Ki"),
					CPU:          resource.MustParse("1930m"),
				},
				{
					InstanceType: "t4g.medium",
					Memory:       resource.MustParse("3377496Ki"),
					CPU:          resource.MustParse("1930m"),
				},
				{
					InstanceType: "t4g.xlarge",
					Memory:       resource.MustParse("15136012Ki"),
					CPU:          resource.MustParse("3920m"),
				},
				{
					InstanceType: "m5.large",
					Memory:       resource.MustParse("7220184Ki"),
					CPU:          resource.MustParse("1930m"),
				},
			} {
				it, ok := instanceTypes[tc.InstanceType]
				Expect(ok).To(BeTrue(), fmt.Sprintf("didn't find instance type %q, add to instanceTypeTestData in ./hack/codegen.sh", tc.InstanceType))

				allocatable := it.Allocatable()
				// We need to ensure that our estimate of the allocatable resources <= the value that kubelet reports.  If it's greater,
				// we can launch nodes that can't actually run the pods.
				Expect(allocatable.Memory().AsApproximateFloat64()).To(BeNumerically("<=", tc.Memory.AsApproximateFloat64()),
					fmt.Sprintf("memory estimate for %s was too large, had %s vs %s", tc.InstanceType, allocatable.Memory().String(), tc.Memory.String()))
				Expect(allocatable.Cpu().AsApproximateFloat64()).To(BeNumerically("<=", tc.CPU.AsApproximateFloat64()),
					fmt.Sprintf("CPU estimate for %s was too large, had %s vs %s", tc.InstanceType, allocatable.Cpu().String(), tc.CPU.String()))
			}
		})
	})
	Context("Insufficient Capacity Error Cache", func() {
		It("should launch instances of different type on second reconciliation attempt with Insufficient Capacity Error Cache fallback", func() {
			awsEnv.EC2API.InsufficientCapacityPools.Set([]fake.CapacityPool{{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "inf2.24xlarge", Zone: "test-zone-1a"}})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pods := []*corev1.Pod{
				coretest.UnschedulablePod(coretest.PodOptions{
					NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1a"},
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("1")},
						Limits:   corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("1")},
					},
				}),
				coretest.UnschedulablePod(coretest.PodOptions{
					NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1a"},
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("1")},
						Limits:   corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("1")},
					},
				}),
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			// it should've tried to pack them on a single inf2.24xlarge then hit an insufficient capacity error
			for _, pod := range pods {
				ExpectNotScheduled(ctx, env.Client, pod)
			}
			nodeNames := sets.New[string]()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceAcceleratorName, "inferentia2"))
				nodeNames.Insert(node.Name)
			}
			Expect(nodeNames.Len()).To(Equal(2))
		})
		It("should launch instances in a different zone on second reconciliation attempt with Insufficient Capacity Error Cache fallback", func() {
			awsEnv.EC2API.InsufficientCapacityPools.Set([]fake.CapacityPool{{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "g5.12xlarge", Zone: "test-zone-1a"}})
			pod := coretest.UnschedulablePod(coretest.PodOptions{
				NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "g5.12xlarge"},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("1")},
					Limits:   corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("1")},
				},
			})
			pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
				{
					Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1a"}},
					}},
				},
			}}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			// it should've tried to pack them in test-zone-1a on a g5.12xlarge then hit insufficient capacity, the next attempt will try test-zone-1b
			ExpectNotScheduled(ctx, env.Client, pod)

			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(SatisfyAll(
				HaveKeyWithValue(corev1.LabelInstanceTypeStable, "g5.12xlarge"),
				HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-1b")))
		})
		It("should launch smaller instances than optimal if larger instance launch results in Insufficient Capacity Error", func() {
			awsEnv.EC2API.InsufficientCapacityPools.Set([]fake.CapacityPool{
				{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "m5.xlarge", Zone: "test-zone-1a"},
			})
			nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      corev1.LabelInstanceType,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"m5.large", "m5.xlarge"},
			})
			pods := []*corev1.Pod{}
			for i := 0; i < 2; i++ {
				pods = append(pods, coretest.UnschedulablePod(coretest.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					},
					NodeSelector: map[string]string{
						corev1.LabelTopologyZone: "test-zone-1a",
					},
				}))
			}
			// Provisions 2 m5.large instances since m5.xlarge was ICE'd
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				ExpectNotScheduled(ctx, env.Client, pod)
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("m5.large"))
			}
		})
		It("should launch instances on later reconciliation attempt with Insufficient Capacity Error Cache expiry", func() {
			awsEnv.EC2API.InsufficientCapacityPools.Set([]fake.CapacityPool{{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "inf2.24xlarge", Zone: "test-zone-1a"}})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod(coretest.PodOptions{
				NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "inf2.24xlarge"},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("2")},
					Limits:   corev1.ResourceList{v1.ResourceAWSNeuron: resource.MustParse("2")},
				},
			})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
			// capacity shortage is over - expire the item from the cache and try again
			awsEnv.EC2API.InsufficientCapacityPools.Set([]fake.CapacityPool{})
			awsEnv.UnavailableOfferingsCache.Delete("inf2.24xlarge", "test-zone-1a", karpv1.CapacityTypeOnDemand)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "inf2.24xlarge"))
		})
		It("should launch instances in a different zone on second reconciliation attempt with Insufficient Capacity Error Cache fallback", func() {
			awsEnv.EC2API.InsufficientCapacityPools.Set([]fake.CapacityPool{{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "p5.48xlarge", Zone: "test-zone-1a"}})
			pod := coretest.UnschedulablePod(coretest.PodOptions{
				NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "p5.48xlarge"},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("1")},
					Limits:   corev1.ResourceList{v1.ResourceNVIDIAGPU: resource.MustParse("1")},
				},
			})
			pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
				{
					Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1a"}},
					}},
				},
			}}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			// it should've tried to pack them in test-zone-1a on a p5.48xlarge then hit insufficient capacity, the next attempt will try test-zone-1b
			ExpectNotScheduled(ctx, env.Client, pod)

			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(SatisfyAll(
				HaveKeyWithValue(corev1.LabelInstanceTypeStable, "p5.48xlarge"),
				HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-1b")))
		})
		It("should launch on-demand capacity if flexible to both spot and on-demand, but spot is unavailable", func() {
			Expect(func() error {
				output, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
				if err != nil {
					return err
				}

				// Call the function with the output and false (indicating it's not the last page)
				_ = func(dito *ec2.DescribeInstanceTypesOutput) bool {
					for _, it := range dito.InstanceTypes {
						awsEnv.EC2API.InsufficientCapacityPools.Add(fake.CapacityPool{
							CapacityType: karpv1.CapacityTypeSpot,
							InstanceType: string(it.InstanceType),
							Zone:         "test-zone-1a",
						})
					}
					return true
				}(output)

				return nil
			}()).To(Succeed())
			nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeSpot, karpv1.CapacityTypeOnDemand}},
				{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1a"}},
			}
			// Spot Unavailable
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
			// include deprioritized instance types
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			// Fallback to OD
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
		})
		It("should return all instance types, even though with no offerings due to Insufficient Capacity Error", func() {
			awsEnv.EC2API.InsufficientCapacityPools.Set([]fake.CapacityPool{
				{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "m5.xlarge", Zone: "test-zone-1a"},
				{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "m5.xlarge", Zone: "test-zone-1b"},
				{CapacityType: karpv1.CapacityTypeSpot, InstanceType: "m5.xlarge", Zone: "test-zone-1a"},
				{CapacityType: karpv1.CapacityTypeSpot, InstanceType: "m5.xlarge", Zone: "test-zone-1b"},
			})
			nodePool.Spec.Template.Spec.Requirements = nil
			nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      corev1.LabelInstanceType,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"m5.xlarge"},
			},
			)
			nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"spot", "on-demand"},
			})

			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			for _, ct := range []string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeSpot} {
				for _, zone := range []string{"test-zone-1a", "test-zone-1b"} {
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov,
						coretest.UnschedulablePod(coretest.PodOptions{
							ResourceRequirements: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
							},
							NodeSelector: map[string]string{
								karpv1.CapacityTypeLabelKey: ct,
								corev1.LabelTopologyZone:    zone,
							},
						}))
				}
			}

			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).To(BeNil())
			instanceTypeNames := sets.New[string]()
			for _, it := range instanceTypes {
				instanceTypeNames.Insert(it.Name)
				if it.Name == "m5.xlarge" {
					// should have no valid offerings
					Expect(it.Offerings.Available()).To(HaveLen(0))
				}
			}
			Expect(instanceTypeNames.Has("m5.xlarge"))
		})
		It("should not return an offering when marking an offering as unavailable in the Insufficient Capacity Error Cache", func() {
			ExpectApplied(ctx, env.Client, nodeClass)

			// Initial list of GetInstanceTypes
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			m5InstanceType, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == string(ec2types.InstanceTypeM5Large)
			})
			Expect(ok).To(BeTrue())
			Expect(m5InstanceType.Offerings.Available()).To(HaveLen(6))

			// Mark spot m5.xlarge instance as unavailable in a few zones, nothing should change
			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, ec2types.InstanceTypeM5Xlarge, "test-zone-1a", karpv1.CapacityTypeSpot, map[string]string{"reason": "test"})
			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, ec2types.InstanceTypeM5Xlarge, "test-zone-1b", karpv1.CapacityTypeSpot, map[string]string{"reason": "test"})
			Expect(err).ToNot(HaveOccurred())
			m5InstanceType, ok = lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == string(ec2types.InstanceTypeM5Large)
			})
			Expect(ok).To(BeTrue())
			Expect(m5InstanceType.Offerings.Available()).To(HaveLen(6))

			// Mark spot m5.large instance in test-zone-1a as unavailable
			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, ec2types.InstanceTypeM5Large, "test-zone-1a", karpv1.CapacityTypeSpot, map[string]string{"reason": "test"})
			instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			m5InstanceType, ok = lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == string(ec2types.InstanceTypeM5Large)
			})
			Expect(ok).To(BeTrue())
			Expect(m5InstanceType.Offerings.Available()).To(HaveLen(5))
			Expect(m5InstanceType.Offerings.Compatible(scheduling.NewLabelRequirements(map[string]string{
				corev1.LabelTopologyZone:    "test-zone-1a",
				karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeSpot,
			}))[0].Available).To(BeFalse())

			// Mark on-demand m5.large instance in test-zone-1b and test-zone-1c as unavailable
			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, ec2types.InstanceTypeM5Large, "test-zone-1b", karpv1.CapacityTypeOnDemand, map[string]string{"reason": "test"})
			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, ec2types.InstanceTypeM5Large, "test-zone-1c", karpv1.CapacityTypeOnDemand, map[string]string{"reason": "test"})

			instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			m5InstanceType, ok = lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == string(ec2types.InstanceTypeM5Large)
			})
			Expect(ok).To(BeTrue())
			Expect(m5InstanceType.Offerings.Available()).To(HaveLen(3))
			Expect(m5InstanceType.Offerings.Compatible(scheduling.NewLabelRequirements(map[string]string{
				corev1.LabelTopologyZone:    "test-zone-1a",
				karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeSpot,
			}))[0].Available).To(BeFalse())
			Expect(m5InstanceType.Offerings.Compatible(scheduling.NewLabelRequirements(map[string]string{
				corev1.LabelTopologyZone:    "test-zone-1b",
				karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand,
			}))[0].Available).To(BeFalse())
			Expect(m5InstanceType.Offerings.Compatible(scheduling.NewLabelRequirements(map[string]string{
				corev1.LabelTopologyZone:    "test-zone-1c",
				karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand,
			}))[0].Available).To(BeFalse())
		})
		It("should not return a capacity type when marking a capacity type as unavailable in the Insufficient Capacity Error Cache", func() {
			ExpectApplied(ctx, env.Client, nodeClass)

			// Initial list of GetInstanceTypes
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			capacityTypes := sets.New[string]()
			for _, it := range instanceTypes {
				for _, of := range it.Offerings.Available() {
					capacityTypes.Insert(of.CapacityType())
				}
			}

			Expect(capacityTypes).To(HaveLen(2))
			Expect(capacityTypes.UnsortedList()).To(ConsistOf([]string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeSpot}))

			// Mark one of the zones as unavailable
			awsEnv.UnavailableOfferingsCache.MarkCapacityTypeUnavailable(karpv1.CapacityTypeSpot)

			// Initial list of GetInstanceTypes
			instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			capacityTypes = sets.New[string]()
			for _, it := range instanceTypes {
				for _, of := range it.Offerings.Available() {
					capacityTypes.Insert(of.CapacityType())
				}
			}
			Expect(capacityTypes).To(HaveLen(1))
			Expect(capacityTypes.UnsortedList()).To(ConsistOf([]string{karpv1.CapacityTypeOnDemand}))
		})
		It("should not return a zone when marking a zone as unavailable in the Insufficient Capacity Error Cache", func() {
			ExpectApplied(ctx, env.Client, nodeClass)

			// Initial list of GetInstanceTypes
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			zones := sets.New[string]()
			for _, it := range instanceTypes {
				for _, of := range it.Offerings.Available() {
					zones.Insert(of.Zone())
				}
			}

			Expect(zones).To(HaveLen(3))
			Expect(zones.UnsortedList()).To(ConsistOf([]string{"test-zone-1a", "test-zone-1b", "test-zone-1c"}))

			// Mark one of the zones as unavailable
			for _, subnet := range test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()) {
				awsEnv.UnavailableOfferingsCache.MarkSubnetUnavailable(subnet)
			}

			// Initial list of GetInstanceTypes
			instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			zones = sets.New[string]()
			for _, it := range instanceTypes {
				for _, of := range it.Offerings.Available() {
					zones.Insert(of.Zone())
				}
			}
			Expect(zones).To(HaveLen(2))
			Expect(zones.UnsortedList()).To(ConsistOf([]string{"test-zone-1b", "test-zone-1c"}))
		})
	})
	Context("CapacityType", func() {
		It("should default to on-demand", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
		})
		It("should launch spot capacity if flexible to both spot and on demand", func() {
			nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeSpot, karpv1.CapacityTypeOnDemand}}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeSpot))
		})
		It("should fail to launch capacity when there is no zonal availability for spot", func() {
			now := time.Now()
			awsEnv.EC2API.DescribeSpotPriceHistoryBehavior.Output.Set(&ec2.DescribeSpotPriceHistoryOutput{
				SpotPriceHistory: []ec2types.SpotPrice{
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     "m5.large",
						SpotPrice:        aws.String("0.004"),
						Timestamp:        &now,
					},
				},
			})
			Expect(awsEnv.PricingProvider.UpdateSpotPricing(ctx)).To(Succeed())

			nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeSpot}},
				{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"m5.large"}},
				{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1b"}},
			}

			// Instance type with no zonal availability for spot shouldn't be scheduled
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should succeed to launch spot instance when zonal availability exists", func() {
			now := time.Now()
			awsEnv.EC2API.DescribeSpotPriceHistoryBehavior.Output.Set(&ec2.DescribeSpotPriceHistoryOutput{
				SpotPriceHistory: []ec2types.SpotPrice{
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     "m5.large",
						SpotPrice:        aws.String("0.004"),
						Timestamp:        &now,
					},
				},
			})
			Expect(awsEnv.PricingProvider.UpdateSpotPricing(ctx)).To(Succeed())

			// not restricting to the zone so we can get any zone
			nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeSpot}},
				{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"m5.large"}},
			}

			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.NodePoolLabelKey, nodePool.Name))
		})
	})
	Context("Ephemeral Storage", func() {
		BeforeEach(func() {
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2@latest"}}
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{
				{
					DeviceName: aws.String("/dev/xvda"),
					EBS: &v1.BlockDevice{
						SnapshotID:               aws.String("snap-xxxxxxxx"),
						VolumeInitializationRate: aws.Int32(100),
					},
				},
			}
		})
		It("should default to EBS defaults when volumeSize is not defined in blockDeviceMappings for custom AMIs", func() {
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyCustom)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Tags: map[string]string{
						"*": "*",
					},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(*node.Status.Capacity.StorageEphemeral()).To(Equal(resource.MustParse("20Gi")))
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.ForEach(func(ltInput *ec2.CreateLaunchTemplateInput) {
				Expect(ltInput.LaunchTemplateData.BlockDeviceMappings).To(HaveLen(1))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].DeviceName).To(Equal("/dev/xvda"))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].Ebs.SnapshotId).To(Equal("snap-xxxxxxxx"))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].Ebs.VolumeInitializationRate).To(Equal(int32(100)))
			})
		})
		It("should default to EBS defaults when volumeSize is not defined in blockDeviceMappings for AL2 Root volume", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(*node.Status.Capacity.StorageEphemeral()).To(Equal(resource.MustParse("20Gi")))
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.ForEach(func(ltInput *ec2.CreateLaunchTemplateInput) {
				Expect(ltInput.LaunchTemplateData.BlockDeviceMappings).To(HaveLen(1))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].DeviceName).To(Equal("/dev/xvda"))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].Ebs.SnapshotId).To(Equal("snap-xxxxxxxx"))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].Ebs.VolumeInitializationRate).To(Equal(int32(100)))
			})
		})
		It("should default to EBS defaults when volumeSize is not defined in blockDeviceMappings for AL2023 Root volume", func() {
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2023@latest"}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(*node.Status.Capacity.StorageEphemeral()).To(Equal(resource.MustParse("20Gi")))
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.ForEach(func(ltInput *ec2.CreateLaunchTemplateInput) {
				Expect(ltInput.LaunchTemplateData.BlockDeviceMappings).To(HaveLen(1))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].DeviceName).To(Equal("/dev/xvda"))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].Ebs.SnapshotId).To(Equal("snap-xxxxxxxx"))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].Ebs.VolumeInitializationRate).To(Equal(int32(100)))
			})
		})
		It("should default to EBS defaults when volumeSize is not defined in blockDeviceMappings for Bottlerocket Root volume", func() {
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}
			nodeClass.Spec.BlockDeviceMappings[0].DeviceName = aws.String("/dev/xvdb")
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(*node.Status.Capacity.StorageEphemeral()).To(Equal(resource.MustParse("20Gi")))
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.ForEach(func(ltInput *ec2.CreateLaunchTemplateInput) {
				Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
				Expect(ltInput.LaunchTemplateData.BlockDeviceMappings).To(HaveLen(1))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].DeviceName).To(Equal("/dev/xvdb"))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].Ebs.SnapshotId).To(Equal("snap-xxxxxxxx"))
				Expect(*ltInput.LaunchTemplateData.BlockDeviceMappings[0].Ebs.VolumeInitializationRate).To(Equal(int32(100)))
			})
		})
	})
	Context("Incomplete Block Device Mappings", func() {
		// The validation controller rejects these, but instance types are still listed for an EC2NodeClass that isn't ready
		DescribeTable("should still compute ephemeral storage",
			func(family, expected string, bdms ...*v1.BlockDeviceMapping) {
				nodeClass.Spec.AMIFamily = lo.ToPtr(family)
				nodeClass.Spec.BlockDeviceMappings = bdms
				it, err := awsEnv.InstanceTypesProvider.Get(ctx, nodeClass, "m5.large")
				Expect(err).ToNot(HaveOccurred())
				Expect(it.Capacity.StorageEphemeral().String()).To(Equal(expected))
			},
			Entry("root volume without ebs", v1.AMIFamilyAL2023, "20Gi", &v1.BlockDeviceMapping{RootVolume: true}),
			Entry("root volume without ebs on a custom AMI", v1.AMIFamilyCustom, "20Gi", &v1.BlockDeviceMapping{RootVolume: true}),
			Entry("ebs without deviceName", v1.AMIFamilyAL2023, "20Gi", &v1.BlockDeviceMapping{EBS: &v1.BlockDevice{VolumeSize: lo.ToPtr("50Gi")}}),
			Entry("ebs without deviceName before the root device", v1.AMIFamilyAL2023, "30Gi",
				&v1.BlockDeviceMapping{EBS: &v1.BlockDevice{VolumeSize: lo.ToPtr("50Gi")}},
				&v1.BlockDeviceMapping{DeviceName: lo.ToPtr("/dev/xvda"), EBS: &v1.BlockDevice{VolumeSize: lo.ToPtr("30Gi")}}),
			Entry("nil entry", v1.AMIFamilyAL2023, "20Gi", nil),
		)
	})
	Context("Resolution Errors", func() {
		var resolver *panickingResolver
		var provider *instancetype.DefaultProvider
		var otherNodeClass *v1.EC2NodeClass
		BeforeEach(func() {
			resolver = &panickingResolver{Resolver: awsEnv.InstanceTypesResolver, panicOn: nodeClass.Name}
			provider = newProviderWithResolver(resolver)
			Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(provider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
			otherNodeClass = nodeClass.DeepCopy()
			otherNodeClass.Name = "other"
		})
		It("should return an error from List and Get for only the affected EC2NodeClass", func() {
			instanceTypes, err := provider.List(ctx, nodeClass)
			Expect(err).To(MatchError(ContainSubstring("recovered from panic, test panic")))
			Expect(instanceTypes).To(BeNil())
			instanceType, err := provider.Get(ctx, nodeClass, "m5.large")
			Expect(err).To(MatchError(ContainSubstring("recovered from panic, test panic")))
			Expect(instanceType).To(BeNil())

			instanceTypes, err = provider.List(ctx, otherNodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())
		})
		It("should log the EC2NodeClass and the stack", func() {
			var logs strings.Builder
			logger := funcr.New(func(_, args string) { logs.WriteString(args) }, funcr.Options{})
			_, err := provider.Get(log.IntoContext(ctx, logger), nodeClass, "m5.large")
			Expect(err).To(HaveOccurred())
			Expect(logs.String()).To(ContainSubstring(nodeClass.Name))
			Expect(logs.String()).To(ContainSubstring("panickingResolver"))
		})
		It("should release its locks and not cache the failure", func() {
			_, err := provider.List(ctx, nodeClass)
			Expect(err).To(HaveOccurred())
			// These take the write locks, so they would block if a read lock had leaked
			done := make(chan error, 1)
			go func() {
				done <- errors.Join(provider.UpdateInstanceTypes(ctx), provider.UpdateInstanceTypeOfferings(ctx))
			}()
			Eventually(done, 10*time.Second).Should(Receive(BeNil()))

			resolver.panicOn = ""
			instanceTypes, err := provider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())
		})
		It("should return an error to every concurrent caller", func() {
			errs := make([]error, 20)
			var wg sync.WaitGroup
			for i := range errs {
				wg.Go(func() {
					defer GinkgoRecover()
					_, errs[i] = provider.List(ctx, nodeClass)
				})
			}
			wg.Wait()
			Expect(errs).To(HaveEach(MatchError(ContainSubstring("recovered from panic"))))
		})
		It("should provision with a NodePool whose instance types resolve", func() {
			isolated := cloudprovider.New(provider, awsEnv.InstanceProvider, events.NewRecorder(&record.FakeRecorder{}),
				env.Client, awsEnv.AMIProvider, awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.InstanceTypeStore, lo.ToPtr(""), awsEnv.RootVolumeProvider)
			isolatedProv := provisioning.NewProvisioner(env.Client, events.NewRecorder(&record.FakeRecorder{}), isolated, cluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client), prediction.NewStore(env.Client))
			otherNodePool := nodePool.DeepCopy()
			otherNodePool.Name = "other"
			otherNodePool.Spec.Template.Spec.NodeClassRef.Name = otherNodeClass.Name
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, otherNodePool, otherNodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, isolated, isolatedProv, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.NodePoolLabelKey, otherNodePool.Name))
		})
	})
	Context("Volume Attachment Limits", func() {
		DescribeTable("should only launch nodes that can attach every EBS volume a pod uses",
			func(volumes int, schedulable bool) {
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"t3.large"},
				})
				storageClass := coretest.StorageClass(coretest.StorageClassOptions{
					Provisioner:       lo.ToPtr("ebs.csi.aws.com"),
					VolumeBindingMode: lo.ToPtr(storagev1.VolumeBindingWaitForFirstConsumer),
				})
				pvcs := lo.Times(volumes, func(_ int) *corev1.PersistentVolumeClaim {
					return coretest.PersistentVolumeClaim(coretest.PersistentVolumeClaimOptions{StorageClassName: lo.ToPtr(storageClass.Name)})
				})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass, storageClass)
				for _, pvc := range pvcs {
					ExpectApplied(ctx, env.Client, pvc)
				}
				pod := coretest.UnschedulablePod(coretest.PodOptions{
					PersistentVolumeClaims: lo.Map(pvcs, func(pvc *corev1.PersistentVolumeClaim, _ int) string { return pvc.Name }),
				})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				if schedulable {
					ExpectScheduled(ctx, env.Client, pod)
				} else {
					ExpectNotScheduled(ctx, env.Client, pod)
				}
			},
			// t3.large allows 27 EBS attachments, one of which is the root volume
			Entry("26 volumes", 26, true),
			Entry("27 volumes", 27, false),
		)
	})
	Context("Metadata Options", func() {
		It("should default metadata options on generated launch template", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.ForEach(func(ltInput *ec2.CreateLaunchTemplateInput) {
				Expect(ltInput.LaunchTemplateData.MetadataOptions.HttpEndpoint).To(Equal(ec2types.LaunchTemplateInstanceMetadataEndpointStateEnabled))
				Expect(ltInput.LaunchTemplateData.MetadataOptions.HttpProtocolIpv6).To(Equal(ec2types.LaunchTemplateInstanceMetadataProtocolIpv6Disabled))
				Expect(lo.FromPtr(ltInput.LaunchTemplateData.MetadataOptions.HttpPutResponseHopLimit)).To(Equal(int32(1)))
				Expect(ltInput.LaunchTemplateData.MetadataOptions.HttpTokens).To(Equal(ec2types.LaunchTemplateHttpTokensStateRequired))
			})
		})
		It("should set metadata options on generated launch template from nodePool configuration", func() {
			nodeClass.Spec.MetadataOptions = &v1.MetadataOptions{
				HTTPEndpoint:            aws.String(string(ec2types.LaunchTemplateInstanceMetadataEndpointStateDisabled)),
				HTTPProtocolIPv6:        aws.String(string(ec2types.LaunchTemplateInstanceMetadataProtocolIpv6Enabled)),
				HTTPPutResponseHopLimit: aws.Int64(1),
				HTTPTokens:              aws.String(string(ec2types.LaunchTemplateHttpTokensStateOptional)),
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.ForEach(func(ltInput *ec2.CreateLaunchTemplateInput) {
				Expect(ltInput.LaunchTemplateData.MetadataOptions.HttpEndpoint).To(Equal(ec2types.LaunchTemplateInstanceMetadataEndpointStateDisabled))
				Expect(ltInput.LaunchTemplateData.MetadataOptions.HttpProtocolIpv6).To(Equal(ec2types.LaunchTemplateInstanceMetadataProtocolIpv6Enabled))
				Expect(lo.FromPtr(ltInput.LaunchTemplateData.MetadataOptions.HttpPutResponseHopLimit)).To(Equal(int32(1)))
				Expect(ltInput.LaunchTemplateData.MetadataOptions.HttpTokens).To(Equal(ec2types.LaunchTemplateHttpTokensStateOptional))
			})
		})
	})
	Context("Offerings", func() {
		It("should create a single offering per instance pool", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			// Test twice to ensure we get the same result for a cache miss and hit
			for range 2 {
				instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
				Expect(err).ToNot(HaveOccurred())
				type instancePool struct {
					instanceType string
					zone         string
					capacityType string
				}
				pools := sets.New[instancePool]()
				for _, it := range instanceTypes {
					for _, o := range it.Offerings {
						pool := instancePool{
							instanceType: it.Name,
							zone:         o.Zone(),
							capacityType: o.CapacityType(),
						}
						Expect(pools.Has(pool)).To(BeFalse())
						pools.Insert(pool)
					}
				}
			}
		})
	})
	Context("Provider Cache", func() {
		It("should return the same set of instance types from the cache when no changes are made", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			list1, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			list2, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			ExpectSameInstanceTypeLists(list1, list2)
		})
		// Keeping the Cache testing in one IT block to validate the combinatorial expansion of instance types generated by different configs
		It("changes to kubelet configuration fields should result in a different set of instances types", func() {
			// We should expect these kubelet configuration fields to change the result of the instance type call
			// kubelet.kubeReserved
			// kubelet.systemReserved
			// kubelet.evictionHard
			// kubelet.maxPods
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				KubeReserved:   map[string]string{string(corev1.ResourceCPU): "1"},
				SystemReserved: map[string]string{string(corev1.ResourceCPU): "1"},
				EvictionHard:   map[string]string{"memory.available": "5%"},
				EvictionSoft:   map[string]string{"nodefs.available": "10%"},
				EvictionSoftGracePeriod: map[string]metav1.Duration{
					"nodefs.available": {Duration: time.Minute},
				},
				MaxPods: lo.ToPtr(intstr.FromInt32(10)),
			})
			kubeletChanges := []v1.KubeletConfiguration{
				test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{KubeReserved: map[string]string{string(corev1.ResourceCPU): "20"}}),
				test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{SystemReserved: map[string]string{string(corev1.ResourceMemory): "10Gi"}}),
				test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{EvictionHard: map[string]string{"memory.available": "52%"}}),
				test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{MaxPods: lo.ToPtr(intstr.FromInt32(20))}),
			}
			ExpectApplied(ctx, env.Client, nodeClass)
			// Adding the general set of to the instancetype into the cache
			fullInstanceTypeResult, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).To(BeNil())

			instanceTypeResults := [][]*corecloudprovider.InstanceType{fullInstanceTypeResult}
			sorted := nodePool.DeepCopy()
			for _, change := range kubeletChanges {
				nodePool = sorted.DeepCopy()
				// spec.kubelet is a map, so a change is applied by overriding the keys it sets
				// and leaving the rest of the configuration in place.
				for k, v := range change {
					nodeClass.Spec.Kubelet[k] = v
				}
				// Calling the provider and storing the instance type list to the instancetype provider cache
				_, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).To(BeNil())
				// We are making sure to pull from the cache
				instancetypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).To(BeNil())
				instanceTypeResults = append(instanceTypeResults, instancetypes)
			}

			// Based on the nodeclass configuration, we expect to have 4 unique set of instance types
			ExpectUniqueInstanceTypeLists(instanceTypeResults...)
		})
		It("changes to nodeclass fields should result in a different set of instances types", func() {
			// We should expect these nodeclass fields to change the result of the instance type
			// nodeClass.instanceStorePolicy
			// nodeClass.amiSelectorTerms (alias)
			// nodeClass.blockDeviceMapping.rootVolume
			// nodeClass.blockDeviceMapping.volumeSize
			// nodeClass.blockDeviceMapping.deviceName
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{
				{
					DeviceName: lo.ToPtr("/dev/xvda"),
					EBS:        &v1.BlockDevice{VolumeSize: aws.String("20G")},
					RootVolume: false,
				},
			}
			nodeClassChanges := []*v1.EC2NodeClass{
				{Spec: v1.EC2NodeClassSpec{InstanceStorePolicy: lo.ToPtr(v1.InstanceStorePolicyRAID0)}},
				{Spec: v1.EC2NodeClassSpec{AMISelectorTerms: []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}}},
				{
					Spec: v1.EC2NodeClassSpec{
						BlockDeviceMappings: []*v1.BlockDeviceMapping{
							{
								DeviceName: lo.ToPtr("/dev/xvda"),
								EBS:        &v1.BlockDevice{VolumeSize: aws.String("20G")},
								RootVolume: false,
							},
							{
								DeviceName: lo.ToPtr("/dev/sda1"),
								EBS:        &v1.BlockDevice{VolumeSize: aws.String("10G")},
								RootVolume: true,
							},
						},
					},
				},
				{
					Spec: v1.EC2NodeClassSpec{
						BlockDeviceMappings: []*v1.BlockDeviceMapping{{
							DeviceName: lo.ToPtr("/dev/xvda"),
							EBS:        &v1.BlockDevice{VolumeSize: aws.String("15G")},
							RootVolume: false,
						}},
					},
				},
				{
					Spec: v1.EC2NodeClassSpec{
						BlockDeviceMappings: []*v1.BlockDeviceMapping{{
							DeviceName: lo.ToPtr("/dev/yvda"),
							EBS:        &v1.BlockDevice{VolumeSize: aws.String("25G")},
							RootVolume: true,
						}},
					},
				},
			}
			ExpectApplied(ctx, env.Client, nodeClass)
			nodePool.Spec.Template.Spec.NodeClassRef.Name = nodeClass.Name
			// Adding the general set of to the instancetype into the cache
			fullInstanceTypeResult, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).To(BeNil())

			instanceTypeResults := [][]*corecloudprovider.InstanceType{fullInstanceTypeResult}
			sorted := nodeClass.DeepCopy()
			for _, change := range nodeClassChanges {
				nodeClass = sorted.DeepCopy()
				Expect(mergo.Merge(nodeClass, change, mergo.WithOverride)).To(BeNil())
				// Calling the provider and storing the instance type list to the instancetype provider cache
				_, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).To(BeNil())
				// We are making sure to pull from the cache
				its, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).To(BeNil())
				instanceTypeResults = append(instanceTypeResults, its)
			}

			// Based on the nodeclass configuration, we expect to have 5 unique set of instance types
			ExpectUniqueInstanceTypeLists(instanceTypeResults...)
		})
		It("updates to the instanceTypeInfo should result in a different set of instance types", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			// Initial list of GetInstanceTypes
			list1, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			// Update the instance types but don't change anything -- everything should remain cached
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx))
			list2, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			ExpectSameInstanceTypeLists(list1, list2)

			// Now, update the instance types, we should refresh the cache
			out, err := awsEnv.EC2API.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{})
			Expect(err).ToNot(HaveOccurred())
			awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{
				InstanceTypes: append([]ec2types.InstanceTypeInfo{}, out.InstanceTypes[1:]...), // Drop one of the instance types from the response
			})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx))

			list3, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			ExpectUniqueInstanceTypeLists(list2, list3)
		})
		It("updates to the instanceTypeOfferingInfo should result in a different set of instance types", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			// Initial list of GetInstanceTypes
			list1, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			// Update the instance types but don't change anything -- everything should remain cached
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx))
			list2, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			ExpectSameInstanceTypeLists(list1, list2)

			// Now, update the instance types, we should refresh the cache
			out, err := awsEnv.EC2API.DescribeInstanceTypeOfferings(ctx, &ec2.DescribeInstanceTypeOfferingsInput{})
			Expect(err).ToNot(HaveOccurred())

			awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{InstanceTypeOfferings: append(
				[]ec2types.InstanceTypeOffering{
					{
						InstanceType: "m5.xlarge",
						Location:     lo.ToPtr("test-zone-1c"),
					},
				},
				out.InstanceTypeOfferings..., // Add an instance type offering option
			)})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx))

			list3, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			ExpectUniqueInstanceTypeLists(list2, list3)
		})
		It("returning an ICE error only results in a cache miss for that instance type", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			// Initial list of GetInstanceTypes
			list1, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, "m5.xlarge", "test-zone-1a", karpv1.CapacityTypeSpot, map[string]string{"reason": "test"})
			list2, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			// Only the m5.xlarge instance type should cache miss
			Expect(list2).To(HaveLen(len(list1)))
			for _, it2 := range list2 {
				it, ok := lo.Find(list1, func(it *corecloudprovider.InstanceType) bool {
					return it.Name == it2.Name
				})
				Expect(ok).To(BeTrue())
				if it2.Name == "m5.xlarge" {
					Expect(it2).ToNot(Equal(it))
					for _, of2 := range it2.Offerings {
						Expect(it.Offerings).ToNot(ContainElement(BeIdenticalTo(of2)))
					}
				} else {
					Expect(it2).To(Equal(it))
					Expect(it2.Offerings).To(ContainElements(lo.Map(it.Offerings, func(of *corecloudprovider.Offering, _ int) any { return BeIdenticalTo(of) })...))
				}
			}
		})
		It("returning an ICE error for capacity type results in a cache miss for every instance type", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			// Initial list of GetInstanceTypes
			list1, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			awsEnv.UnavailableOfferingsCache.MarkCapacityTypeUnavailable(karpv1.CapacityTypeSpot)
			list2, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			Expect(list2).To(HaveLen(len(list1)))
			for _, it2 := range list2 {
				it, ok := lo.Find(list1, func(it *corecloudprovider.InstanceType) bool {
					return it.Name == it2.Name
				})
				Expect(ok).To(BeTrue())
				for _, of2 := range it2.Offerings {
					Expect(it.Offerings).ToNot(ContainElement(BeIdenticalTo(of2)))
				}
			}

			for _, subnet := range test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()) {
				awsEnv.UnavailableOfferingsCache.MarkSubnetUnavailable(subnet)
			}
			list3, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			Expect(list3).To(HaveLen(len(list2)))
			for _, it3 := range list3 {
				it2, ok := lo.Find(list2, func(it2 *corecloudprovider.InstanceType) bool {
					return it2.Name == it3.Name
				})
				Expect(ok).To(BeTrue())
				for _, of3 := range it3.Offerings {
					Expect(it2.Offerings).ToNot(ContainElement(BeIdenticalTo(of3)))
				}
			}
		})
	})
	Context("Tenancy", func() {
		It("Should use default tenancy when no requirement is given for tenancy", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceTenancy, string(ec2types.TenancyDefault)))
		})
		It("Should use default tenancy if tenancy requirement specifies both default and dedicated tenancies", func() {
			nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{
					Key:      v1.LabelInstanceTenancy,
					Operator: corev1.NodeSelectorOpIn,
					Values: []string{
						string(ec2types.TenancyDefault),
						string(ec2types.TenancyDedicated),
					},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceTenancy, string(ec2types.TenancyDefault)))
		})
		It("Should launch with default tenancy when required", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)

			pod := coretest.UnschedulablePod(coretest.PodOptions{
				NodeSelector: map[string]string{v1.LabelInstanceTenancy: string(ec2types.TenancyDefault)},
			})

			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceTenancy, string(ec2types.TenancyDefault)))
		})
		It("Should launch with dedicated tenancy when required", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)

			pod := coretest.UnschedulablePod(coretest.PodOptions{
				NodeSelector: map[string]string{v1.LabelInstanceTenancy: string(ec2types.TenancyDedicated)},
			})

			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(v1.LabelInstanceTenancy, string(ec2types.TenancyDedicated)))
		})
		DescribeTable(
			"does not allow tenancy violations",
			func(npTenancy string, podTenancy string) {
				nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
					{
						Key:      v1.LabelInstanceTenancy,
						Operator: corev1.NodeSelectorOpIn,
						Values: []string{
							npTenancy,
						},
					},
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				pod := coretest.UnschedulablePod(coretest.PodOptions{
					NodeSelector: map[string]string{v1.LabelInstanceTenancy: podTenancy},
				})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			},
			Entry("dedicated np", string(ec2types.TenancyDedicated), string(ec2types.TenancyDefault)),
			Entry("default np", string(ec2types.TenancyDefault), string(ec2types.TenancyDedicated)),
		)
	})
	It("should not cause data races when calling List() simultaneously", func() {
		mu := sync.RWMutex{}
		var instanceTypeOrder []string
		wg := sync.WaitGroup{}
		for range 10000 {
			wg.Go(func() {
				defer GinkgoRecover()
				instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				// Sort everything in parallel and ensure that we don't get data races
				sort.Slice(instanceTypes, func(i, j int) bool {
					return instanceTypes[i].Name < instanceTypes[j].Name
				})
				// Get the ordering of the instance types based on name
				tempInstanceTypeOrder := lo.Map(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) string {
					return i.Name
				})
				// Expect that all the elements in the instance type list are unique
				Expect(lo.Uniq(tempInstanceTypeOrder)).To(HaveLen(len(tempInstanceTypeOrder)))

				// We have to lock since we are doing simultaneous access to this value
				mu.Lock()
				if len(instanceTypeOrder) == 0 {
					instanceTypeOrder = tempInstanceTypeOrder
				} else {
					Expect(tempInstanceTypeOrder).To(BeEquivalentTo(instanceTypeOrder))
				}
				mu.Unlock()
			})
		}
		wg.Wait()
	})
	Context("Capacity Blocks", func() {
		const crInstanceType = "c6g.large"
		const crZone = "test-zone-1a"
		const crID = "cr-123"
		const crCapacity = 1
		BeforeEach(func() {
			awsEnv.CapacityReservationProvider.SetAvailableInstanceCount(crID, crCapacity)
			nodeClass.Status.CapacityReservations = []v1.CapacityReservation{{
				AvailabilityZone: crZone,
				ID:               crID,
				InstanceType:     crInstanceType,
				ReservationType:  v1.CapacityReservationTypeCapacityBlock,
			}}
		})
		DescribeTable(
			"should create an offering for a capacity block",
			func(state v1.CapacityReservationState) {
				nodeClass.Status.CapacityReservations[0].State = state
				instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				var instanceType *corecloudprovider.InstanceType
				for _, it := range instanceTypes {
					if it.Name == crInstanceType {
						instanceType = it
						break
					}
				}
				Expect(instanceType).ToNot(BeNil())

				var offering *corecloudprovider.Offering
				for _, o := range instanceType.Offerings {
					if o.CapacityType() == karpv1.CapacityTypeReserved {
						if offering != nil {
							Fail("only a single reserved offering should exist")
						}
						offering = o
					}
				}
				Expect(offering).ToNot(BeNil())

				Expect(offering.Requirements.Has(karpv1.CapacityTypeLabelKey)).To(BeTrue())
				Expect(offering.Requirements.Get(karpv1.CapacityTypeLabelKey).Any()).To(Equal(karpv1.CapacityTypeReserved))
				Expect(offering.Requirements.Has(corev1.LabelTopologyZone)).To(BeTrue())
				Expect(offering.Requirements.Get(corev1.LabelTopologyZone).Any()).To(Equal(crZone))
				Expect(offering.Requirements.Has(v1.LabelCapacityReservationType)).To(BeTrue())
				Expect(offering.Requirements.Get(v1.LabelCapacityReservationType).Any()).To(Equal(string(v1.CapacityReservationTypeCapacityBlock)))
				Expect(offering.Requirements.Has(v1.LabelCapacityReservationID)).To(BeTrue())
				Expect(offering.Requirements.Get(v1.LabelCapacityReservationID).Any()).To(Equal(crID))
				Expect(offering.Available).To(Equal(state != v1.CapacityReservationStateExpiring))
				// An expiring reservation is transient, not NodeClass-incompatible.
				Expect(offering.Compatible).To(BeTrue())
				Expect(offering.ReservationCapacity).To(Equal(crCapacity))
			},
			Entry("when the capacity block is active", v1.CapacityReservationStateActive),
			Entry("when the capacity block is expiring", v1.CapacityReservationStateExpiring),
		)
		// resolveReservedOffering resolves the instance type list and returns the reserved offering for the given
		// reservation ID (nil if not present).
		resolveReservedOffering := func(reservationID string) *corecloudprovider.Offering {
			GinkgoHelper()
			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == crInstanceType })
			Expect(ok).To(BeTrue())
			offering, _ := lo.Find(it.Offerings, func(o *corecloudprovider.Offering) bool {
				return o.CapacityType() == karpv1.CapacityTypeReserved && o.Requirements.Get(v1.LabelCapacityReservationID).Any() == reservationID
			})
			return offering
		}
		It("should decouple Available (health) from ReservationCapacity (slots) when the reservation is ICE'd", func() {
			// Baseline: a healthy reservation resolves to Available with its configured capacity.
			offering := resolveReservedOffering(crID)
			Expect(offering).ToNot(BeNil())
			Expect(offering.Available).To(BeTrue())
			Expect(offering.ReservationCapacity).To(Equal(crCapacity))

			// Mark the reservation ICE'd via the shared unavailable-offerings cache (scoped by reservation ID, the same
			// channel the launch path uses).
			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, ec2types.InstanceType(crInstanceType), crZone, karpv1.CapacityTypeReserved, map[string]string{"reason": "test"}, awscache.WithReservationID(crID))

			// Re-resolve: Available flips to false (ICE'd) while ReservationCapacity is untouched (>0), proving the two
			// axes are independent.
			offering = resolveReservedOffering(crID)
			Expect(offering).ToNot(BeNil())
			Expect(offering.Available).To(BeFalse())
			Expect(offering.Compatible).To(BeTrue(), "an ICE'd reservation is transient")
			Expect(offering.ReservationCapacity).To(Equal(crCapacity))
			Expect(offering.ReservationCapacity).To(BeNumerically(">", 0))
		})
		It("should list a reservation the NodeClass can't use as Available=false and Compatible=false", func() {
			// None of the fake instance types advertise nested virtualization.
			nodeClass.Spec.CPUOptions = &v1.CPUOptions{NestedVirtualization: lo.ToPtr("enabled")}
			offering := resolveReservedOffering(crID)
			Expect(offering).ToNot(BeNil())
			Expect(offering.Available).To(BeFalse())
			Expect(offering.Compatible).To(BeFalse())
			Expect(offering.ReservationCapacity).To(Equal(crCapacity))
			ExpectOfferingsState(listOfferings(ctx, nodeClass, crInstanceType), false, false)

			nodeClass.Spec.CPUOptions = nil
			offering = resolveReservedOffering(crID)
			Expect(offering).ToNot(BeNil())
			Expect(offering.Available).To(BeTrue())
			Expect(offering.Compatible).To(BeTrue())
		})
		// Only NodeClass incompatibility makes a reservation incompatible.
		It("should leave a reservation in a zone without a NodeClass subnet Available=false and Compatible=true", func() {
			nodeClass.Status.Subnets = lo.Filter(nodeClass.Status.Subnets, func(s v1.Subnet, _ int) bool { return s.Zone != crZone })
			offering := resolveReservedOffering(crID)
			Expect(offering).ToNot(BeNil())
			Expect(offering.Available).To(BeFalse())
			Expect(offering.Compatible).To(BeTrue())
		})
		It("should leave a zonally shifted reservation Available=false and Compatible=true", func() {
			awsEnv.ARCZonalShiftAPI.GetManagedResourceBehavior.Output.Set(&arczonalshift.GetManagedResourceOutput{
				ZonalShifts: []arczonalshifttypes.ZonalShiftInResource{{
					AwayFrom:      aws.String("tstz1-1a"),
					ExpiryTime:    aws.Time(time.Now().Add(time.Hour)),
					AppliedStatus: arczonalshifttypes.AppliedStatusApplied,
				}},
			})
			Expect(awsEnv.ZonalShiftProvider.UpdateZonalShifts(ctx)).To(Succeed())
			offering := resolveReservedOffering(crID)
			Expect(offering).ToNot(BeNil())
			Expect(offering.Available).To(BeFalse())
			Expect(offering.Compatible).To(BeTrue())
		})
		It("should scope reservation ICE by reservation ID so one reservation's unavailability doesn't poison another sharing its instance type and zone", func() {
			const otherID = "cr-other"
			// A second reservation sharing crInstanceType + crZone but with a distinct ID.
			awsEnv.CapacityReservationProvider.SetAvailableInstanceCount(otherID, 1)
			nodeClass.Status.CapacityReservations = append(nodeClass.Status.CapacityReservations, v1.CapacityReservation{
				AvailabilityZone: crZone,
				ID:               otherID,
				InstanceType:     crInstanceType,
				ReservationType:  v1.CapacityReservationTypeDefault,
			})

			// Mark ONLY crID unavailable.
			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, ec2types.InstanceType(crInstanceType), crZone, karpv1.CapacityTypeReserved, map[string]string{"reason": "test"}, awscache.WithReservationID(crID))

			// The ICE'd reservation is Available=false while the other, sharing its instance type + zone, stays Available.
			icedOffering := resolveReservedOffering(crID)
			Expect(icedOffering).ToNot(BeNil())
			Expect(icedOffering.Available).To(BeFalse())
			otherOffering := resolveReservedOffering(otherID)
			Expect(otherOffering).ToNot(BeNil())
			Expect(otherOffering.Available).To(BeTrue())
		})
	})
	It("should mark offerings as unavailable for zones shifted away from", func() {
		ExpectApplied(ctx, env.Client, nodeClass)

		// before zonal shift, all offerings should be available
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())
		m5InstanceType, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
			return it.Name == string(ec2types.InstanceTypeM5Large)
		})
		Expect(ok).To(BeTrue())
		Expect(m5InstanceType.Offerings.Available()).To(HaveLen(6)) // 3 zones x 2 capacity types

		awsEnv.ARCZonalShiftAPI.GetManagedResourceBehavior.Output.Set(&arczonalshift.GetManagedResourceOutput{
			ZonalShifts: []arczonalshifttypes.ZonalShiftInResource{
				{
					AwayFrom:      aws.String("tstz1-1a"),
					ExpiryTime:    aws.Time(time.Now().Add(time.Hour)),
					AppliedStatus: arczonalshifttypes.AppliedStatusApplied,
				},
			},
		})
		Expect(awsEnv.ZonalShiftProvider.UpdateZonalShifts(ctx)).To(Succeed())

		// after zonal shift, 2 offerings should be available
		instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())
		m5InstanceType, ok = lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
			return it.Name == string(ec2types.InstanceTypeM5Large)
		})
		Expect(ok).To(BeTrue())
		Expect(m5InstanceType.Offerings.Available()).To(HaveLen(4))
		for _, offering := range m5InstanceType.Offerings.Available() {
			Expect(offering.Zone()).ToNot(Equal("test-zone-1a"))
		}
		// A zonal shift is transient, not NodeClass-incompatible.
		Expect(lo.EveryBy(m5InstanceType.Offerings, func(o *corecloudprovider.Offering) bool { return o.Compatible })).To(BeTrue())

		// shift back into the zone, all offerings should be available again
		awsEnv.ARCZonalShiftAPI.GetManagedResourceBehavior.Output.Set(&arczonalshift.GetManagedResourceOutput{
			ZonalShifts: []arczonalshifttypes.ZonalShiftInResource{},
		})
		Expect(awsEnv.ZonalShiftProvider.UpdateZonalShifts(ctx)).To(Succeed())
		instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())
		m5InstanceType, ok = lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
			return it.Name == string(ec2types.InstanceTypeM5Large)
		})
		Expect(ok).To(BeTrue())
		Expect(m5InstanceType.Offerings.Available()).To(HaveLen(6))
	})
	Context("Instance Type and NodeClass Compatibility", func() {
		Context("AMI Compatibility", func() {
			BeforeEach(func() {
				awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{
					InstanceTypes: []ec2types.InstanceTypeInfo{
						{
							InstanceType: "a1.medium",
							ProcessorInfo: &ec2types.ProcessorInfo{
								SupportedArchitectures: []ec2types.ArchitectureType{ec2types.ArchitectureTypeArm64},
							},
							VCpuInfo: &ec2types.VCpuInfo{
								DefaultCores: aws.Int32(1),
								DefaultVCpus: aws.Int32(1),
							},
							MemoryInfo: &ec2types.MemoryInfo{
								SizeInMiB: aws.Int64(2048),
							},
							NetworkInfo: &ec2types.NetworkInfo{
								Ipv4AddressesPerInterface: aws.Int32(4),
								DefaultNetworkCardIndex:   aws.Int32(0),
								NetworkCards: []ec2types.NetworkCardInfo{{
									NetworkCardIndex:         lo.ToPtr(int32(0)),
									MaximumNetworkInterfaces: aws.Int32(2),
								}},
							},
							SupportedUsageClasses: []ec2types.UsageClassType{
								ec2types.UsageClassTypeOnDemand,
								ec2types.UsageClassTypeSpot,
							},
						},
					},
				})
				awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{
					InstanceTypeOfferings: []ec2types.InstanceTypeOffering{
						{
							InstanceType: "a1.medium",
							Location:     aws.String("test-zone-1a"),
							LocationType: ec2types.LocationTypeAvailabilityZone,
						},
						{
							InstanceType: "a1.medium",
							Location:     aws.String("test-zone-1b"),
							LocationType: ec2types.LocationTypeAvailabilityZone,
						},
					},
				})
				Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
			})
			DescribeTable("should mark availability of a1 instance type offerings based on AMI",
				func(AMIFamily string, alias string, expectedAvailability bool) {
					nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
					nodeClass.Spec.AMIFamily = lo.ToPtr(AMIFamily)
					ExpectApplied(ctx, env.Client, nodeClass)

					instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
					Expect(err).ToNot(HaveOccurred())

					a1InstanceType, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
						return it.Name == "a1.medium"
					})
					Expect(found).To(BeTrue(), "a1.medium instance type should exist in the list")

					// All offerings for a1.medium should be marked as unavailable with AL2023
					// All offerings for a1.medium should be marked as available with Bottlerocket
					if expectedAvailability {
						Expect(len(a1InstanceType.Offerings.Available())).To(BeNumerically(">", 0), "a1.medium should have available offerings")
					} else {
						Expect(a1InstanceType.Offerings.Available()).To(HaveLen(0), "a1.medium should not have available offerings")
					}
					// Verify offerings exist but are marked as unavailable
					Expect(a1InstanceType.Offerings).To(Not(BeEmpty()), "a1.medium should have offerings (even if unavailable)")

					for _, offering := range a1InstanceType.Offerings {
						Expect(offering.Available).To(Equal(expectedAvailability),
							fmt.Sprintf("offering for a1.medium in zone %s should be available as %t", offering.Zone(), expectedAvailability))
						Expect(offering.Compatible).To(Equal(expectedAvailability),
							fmt.Sprintf("offering for a1.medium in zone %s should be compatible as %t", offering.Zone(), expectedAvailability))
					}
				},
				Entry("when AMI is AL2023", v1.AMIFamilyAL2023, "al2023@latest", false),
				Entry("when AMI is BottleRocket", v1.AMIFamilyBottlerocket, "bottlerocket@latest", true),
			)
		})
		Context("Network Interfaces", func() {
			It("should mark instance type offering as available when it supports network interface configuration", func() {
				// get offerings before network interface configurations
				ExpectApplied(ctx, env.Client, nodeClass)
				instanceTypesBefore, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).To(BeNil())
				p5InstanceBefore, ok := lo.Find(instanceTypesBefore, func(it *corecloudprovider.InstanceType) bool {
					return it.Name == "p5.48xlarge"
				})
				Expect(ok).To(BeTrue())
				availableOfferingsBefore := len(p5InstanceBefore.Offerings.Available())

				nodeClass.Spec.NetworkInterfaces = []*v1.NetworkInterface{
					{NetworkCardIndex: 0, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeInterface},
					{NetworkCardIndex: 0, DeviceIndex: 1, InterfaceType: v1.InterfaceTypeEFAOnly},
				}
				ExpectApplied(ctx, env.Client, nodeClass)
				instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).To(BeNil())
				p5Instance, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
					return it.Name == "p5.48xlarge"
				})
				Expect(ok).To(BeTrue())
				availableOfferingsAfter := len(p5Instance.Offerings.Available())

				Expect(availableOfferingsAfter).To(Equal(availableOfferingsBefore))
			})
			It("should mark instance type offering as unavailable when it does not support network interface configuration", func() {
				nodeClass.Spec.NetworkInterfaces = []*v1.NetworkInterface{
					{NetworkCardIndex: 0, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeInterface},
					{NetworkCardIndex: 0, DeviceIndex: 1, InterfaceType: v1.InterfaceTypeEFAOnly},
					{NetworkCardIndex: 1, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeEFAOnly},
					{NetworkCardIndex: 2, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeEFAOnly},
					{NetworkCardIndex: 3, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeEFAOnly},
					{NetworkCardIndex: 4, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeEFAOnly},
				}
				ExpectApplied(ctx, env.Client, nodeClass)

				instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).To(BeNil())
				// m6idn.32xlarge only suppports 2 EFAs
				m6idnInstance, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
					return it.Name == "m6idn.32xlarge"
				})
				Expect(ok).To(BeTrue())

				for _, offering := range m6idnInstance.Offerings {
					Expect(offering.Available).To(Equal(false))
					Expect(offering.Compatible).To(BeFalse())
				}

				// Dropping the extra interfaces makes the type compatible again.
				nodeClass.Spec.NetworkInterfaces = nil
				m6idnOfferings := listOfferings(ctx, nodeClass, "m6idn.32xlarge")
				Expect(m6idnOfferings.Available()).ToNot(BeEmpty())
				Expect(lo.EveryBy(m6idnOfferings, func(o *corecloudprovider.Offering) bool { return o.Compatible })).To(BeTrue())
			})
		})
	})
	Context("Network Interfaces", func() {
		It("should calculate max pods according when no EFA-only interfaces used on NC 0", func() {
			nodeClass.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{NetworkCardIndex: 0, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeInterface},
				{NetworkCardIndex: 1, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeEFAOnly},
			}
			ExpectApplied(ctx, env.Client, nodeClass)

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())

			// m6idn.32xlarge supports 8 ENIs on NC 0 and 50 IP address for an ENI
			m6idn, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m6idn.32xlarge"
			})
			Expect(ok).To(BeTrue())
			// max pods = max number of ENIs * (IPv4 Addresses per ENI -1) + 2 = 8 * 49 + 2 = 394
			Expect(m6idn.Capacity.Pods().Value()).To(Equal(int64(394)))
		})
		It("should calculate max pods according to EFA-only interfaces used", func() {
			nodeClass.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{NetworkCardIndex: 0, DeviceIndex: 0, InterfaceType: v1.InterfaceTypeInterface},
				{NetworkCardIndex: 0, DeviceIndex: 1, InterfaceType: v1.InterfaceTypeEFAOnly},
			}
			ExpectApplied(ctx, env.Client, nodeClass)

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(BeNil())

			// m6idn.32xlarge supports 8 ENIs on NC 0 and 50 IP address for an ENI
			m6idn, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m6idn.32xlarge"
			})
			Expect(ok).To(BeTrue())
			// max pods = max number of ENIs * (IPv4 Addresses per ENI -1) + 2 = (8-1) * 49 + 2 = 345
			Expect(m6idn.Capacity.Pods().Value()).To(Equal(int64(345)))
		})
	})
	Context("NodeOverlay Preview Instance Pricing", func() {
		// Simulate a preview instance type that is discoverable via EC2 APIs (allowlisted account)
		// but has no pricing data in the AWS Pricing API or static pricing fallback.
		var previewInstanceType ec2types.InstanceTypeInfo
		BeforeEach(func() {
			// Define a preview instance type that won't exist in any pricing data
			previewInstanceType = ec2types.InstanceTypeInfo{
				InstanceType:                  "p99.48xlarge",
				SupportedUsageClasses:         []ec2types.UsageClassType{"on-demand", "spot"},
				SupportedVirtualizationTypes:  []ec2types.VirtualizationType{"hvm"},
				BurstablePerformanceSupported: aws.Bool(false),
				BareMetal:                     aws.Bool(false),
				Hypervisor:                    "nitro",
				ProcessorInfo: &ec2types.ProcessorInfo{
					Manufacturer:           aws.String("Intel"),
					SupportedArchitectures: []ec2types.ArchitectureType{"x86_64"},
				},
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultCores: aws.Int32(192),
					DefaultVCpus: aws.Int32(192),
				},
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(2048000),
				},
				EbsInfo: &ec2types.EbsInfo{
					EbsOptimizedSupport: "default",
					EbsOptimizedInfo: &ec2types.EbsOptimizedInfo{
						BaselineBandwidthInMbps:  aws.Int32(80000),
						BaselineIops:             aws.Int32(260000),
						BaselineThroughputInMBps: aws.Float64(10000),
						MaximumBandwidthInMbps:   aws.Int32(80000),
						MaximumIops:              aws.Int32(260000),
						MaximumThroughputInMBps:  aws.Float64(10000),
					},
				},
				NetworkInfo: &ec2types.NetworkInfo{
					MaximumNetworkInterfaces:  aws.Int32(15),
					Ipv4AddressesPerInterface: aws.Int32(50),
					DefaultNetworkCardIndex:   aws.Int32(0),
					NetworkCards: []ec2types.NetworkCardInfo{{
						NetworkCardIndex:         aws.Int32(0),
						MaximumNetworkInterfaces: aws.Int32(15),
					}},
				},
			}
			// Override the EC2 API to return only our preview instance type
			awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{
				InstanceTypes: []ec2types.InstanceTypeInfo{previewInstanceType},
			})
			// Make it available in test zones
			awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{
				InstanceTypeOfferings: []ec2types.InstanceTypeOffering{
					{InstanceType: "p99.48xlarge", Location: aws.String("test-zone-1a"), LocationType: "availability-zone"},
					{InstanceType: "p99.48xlarge", Location: aws.String("test-zone-1b"), LocationType: "availability-zone"},
				},
			})
			// Re-hydrate the instance type provider with the preview instance type
			lo.Must0(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx))
			lo.Must0(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx))
		})
		It("should mark offerings as available when a NodeOverlay defines a price for an unpriced instance type", func() {
			// Enable the NodeOverlay feature gate so the overlay price lookup is active
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{
				FeatureGates: coretest.FeatureGates{
					NodeOverlay:      lo.ToPtr(true),
					ReservedCapacity: lo.ToPtr(true),
				},
			}))

			// Create a NodeOverlay that assigns a price to the preview instance type
			overlay := &karpv1alpha1.NodeOverlay{
				ObjectMeta: metav1.ObjectMeta{Name: "preview-price"},
				Spec: karpv1alpha1.NodeOverlaySpec{
					Price: lo.ToPtr("98.32"),
					Requirements: []karpv1alpha1.NodeSelectorRequirement{{
						Key:      corev1.LabelInstanceTypeStable,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"p99.48xlarge"},
					}},
				},
			}
			overlay.StatusConditions().SetTrue(karpv1alpha1.ConditionTypeValidationSucceeded)
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, overlay)

			// Reset caches to force re-evaluation of offerings
			awsEnv.InstanceTypesProvider.Reset()
			lo.Must0(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx))
			lo.Must0(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx))

			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			// The preview instance type should now have available offerings because
			// the NodeOverlay provides a price, satisfying the hasPrice condition
			previewIT, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "p99.48xlarge"
			})
			Expect(found).To(BeTrue())
			Expect(previewIT.Offerings.Available()).ToNot(HaveLen(0))
		})
		It("should not mark offerings as available for unpriced instance types without a NodeOverlay", func() {
			// Enable the NodeOverlay feature gate but don't create any overlay
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{
				FeatureGates: coretest.FeatureGates{
					NodeOverlay:      lo.ToPtr(true),
					ReservedCapacity: lo.ToPtr(true),
				},
			}))

			ExpectApplied(ctx, env.Client, nodePool, nodeClass)

			// Reset caches to force re-evaluation of offerings
			awsEnv.InstanceTypesProvider.Reset()
			lo.Must0(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx))
			lo.Must0(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx))

			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			// Without a NodeOverlay providing a price, the preview instance type
			// should have no available offerings
			previewIT, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "p99.48xlarge"
			})
			Expect(found).To(BeTrue())
			Expect(previewIT.Offerings.Available()).To(HaveLen(0))
			// A missing price is transient (pricing data may arrive), not NodeClass-incompatible.
			ExpectOfferingsState(previewIT.Offerings, false, true)
		})
		It("should not mark offerings as available when NodeOverlay feature gate is disabled", func() {
			// Disable the NodeOverlay feature gate — overlay should have no effect
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{
				FeatureGates: coretest.FeatureGates{
					NodeOverlay:      lo.ToPtr(false),
					ReservedCapacity: lo.ToPtr(true),
				},
			}))

			// Create a NodeOverlay with a price, but the feature gate is off
			overlay := &karpv1alpha1.NodeOverlay{
				ObjectMeta: metav1.ObjectMeta{Name: "preview-price-disabled"},
				Spec: karpv1alpha1.NodeOverlaySpec{
					Price: lo.ToPtr("98.32"),
					Requirements: []karpv1alpha1.NodeSelectorRequirement{{
						Key:      corev1.LabelInstanceTypeStable,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"p99.48xlarge"},
					}},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, overlay)

			// Reset caches to force re-evaluation of offerings
			awsEnv.InstanceTypesProvider.Reset()
			lo.Must0(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx))
			lo.Must0(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx))

			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			// Even with a NodeOverlay present, the feature gate being disabled means
			// the overlay price lookup is skipped — offerings remain unavailable
			previewIT, found := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "p99.48xlarge"
			})
			Expect(found).To(BeTrue())
			Expect(previewIT.Offerings.Available()).To(HaveLen(0))
		})
	})
	Context("Nitro Enclaves", func() {
		// makeNitroEnclaveInstanceType returns a minimal ec2types.InstanceTypeInfo for testing
		// Nitro Enclaves compatibility, parameterized by NitroEnclavesSupport.
		makeNitroEnclaveInstanceType := func(support ec2types.NitroEnclavesSupport) ec2types.InstanceTypeInfo {
			return ec2types.InstanceTypeInfo{
				InstanceType:                  "m5.large",
				SupportedUsageClasses:         []ec2types.UsageClassType{"on-demand", "spot"},
				SupportedVirtualizationTypes:  []ec2types.VirtualizationType{"hvm"},
				BurstablePerformanceSupported: aws.Bool(false),
				BareMetal:                     aws.Bool(false),
				Hypervisor:                    "nitro",
				NitroEnclavesSupport:          support,
				ProcessorInfo: &ec2types.ProcessorInfo{
					Manufacturer:             aws.String("Intel"),
					SupportedArchitectures:   []ec2types.ArchitectureType{"x86_64"},
					SustainedClockSpeedInGhz: aws.Float64(3.1),
				},
				VCpuInfo: &ec2types.VCpuInfo{
					DefaultCores: aws.Int32(1),
					DefaultVCpus: aws.Int32(2),
				},
				MemoryInfo: &ec2types.MemoryInfo{
					SizeInMiB: aws.Int64(8192),
				},
				EbsInfo: &ec2types.EbsInfo{
					EbsOptimizedSupport: "default",
					EbsOptimizedInfo: &ec2types.EbsOptimizedInfo{
						BaselineBandwidthInMbps:  aws.Int32(4750),
						BaselineIops:             aws.Int32(18750),
						BaselineThroughputInMBps: aws.Float64(593.75),
						MaximumBandwidthInMbps:   aws.Int32(4750),
						MaximumIops:              aws.Int32(18750),
						MaximumThroughputInMBps:  aws.Float64(593.75),
					},
					EncryptionSupport: "supported",
					NvmeSupport:       "required",
				},
				NetworkInfo: &ec2types.NetworkInfo{
					MaximumNetworkInterfaces:     aws.Int32(3),
					Ipv4AddressesPerInterface:    aws.Int32(10),
					EncryptionInTransitSupported: aws.Bool(true),
					DefaultNetworkCardIndex:      aws.Int32(0),
					NetworkCards: []ec2types.NetworkCardInfo{{
						NetworkCardIndex:         aws.Int32(0),
						MaximumNetworkInterfaces: aws.Int32(3),
					}},
				},
			}
		}
		BeforeEach(func() {
			awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{
				InstanceTypeOfferings: []ec2types.InstanceTypeOffering{
					{InstanceType: "m5.large", Location: aws.String("test-zone-1a"), LocationType: "availability-zone"},
				},
			})
		})
		It("should isolate cached offering availability by enclave configuration", func() {
			awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{
				InstanceTypes: []ec2types.InstanceTypeInfo{makeNitroEnclaveInstanceType(ec2types.NitroEnclavesSupportUnsupported)},
			})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			availableOfferings := func() corecloudprovider.Offerings {
				instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				m5large, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
					return it.Name == "m5.large"
				})
				Expect(ok).To(BeTrue())
				return m5large.Offerings.Available()
			}

			nodeClass.Spec.EnclaveOptions = nil
			Expect(availableOfferings()).ToNot(BeEmpty())
			nodeClass.Spec.EnclaveOptions = &v1.EnclaveOptions{Enabled: true}
			Expect(availableOfferings()).To(BeEmpty())
			ExpectOfferingsState(listOfferings(ctx, nodeClass, "m5.large"), false, false)

			awsEnv.OfferingCache.Flush()
			Expect(availableOfferings()).To(BeEmpty())
			nodeClass.Spec.EnclaveOptions = &v1.EnclaveOptions{Enabled: false}
			Expect(availableOfferings()).ToNot(BeEmpty())
			ExpectOfferingsState(listOfferings(ctx, nodeClass, "m5.large"), true, true)
		})
	})
	Context("Nested Virtualization", func() {
		It("should isolate cached offering availability by nested virtualization configuration", func() {
			// None of the fake instance types advertise the nested virtualization processor feature, so every
			// offering should be unavailable when nested virtualization is enabled on the NodeClass.
			availableOfferings := func() corecloudprovider.Offerings {
				instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				m5large, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
					return it.Name == "m5.large"
				})
				Expect(ok).To(BeTrue())
				return m5large.Offerings.Available()
			}

			nodeClass.Spec.CPUOptions = nil
			Expect(availableOfferings()).ToNot(BeEmpty())
			nodeClass.Spec.CPUOptions = &v1.CPUOptions{NestedVirtualization: lo.ToPtr("enabled")}
			Expect(availableOfferings()).To(BeEmpty())
			ExpectOfferingsState(listOfferings(ctx, nodeClass, "m5.large"), false, false)

			awsEnv.OfferingCache.Flush()
			Expect(availableOfferings()).To(BeEmpty())
			nodeClass.Spec.CPUOptions = &v1.CPUOptions{NestedVirtualization: lo.ToPtr("disabled")}
			Expect(availableOfferings()).ToNot(BeEmpty())
			Expect(lo.EveryBy(listOfferings(ctx, nodeClass, "m5.large"), func(o *corecloudprovider.Offering) bool { return o.Compatible })).To(BeTrue())
		})
	})
	Context("Transient Unavailability", func() {
		It("should leave an ICE'd offering Compatible", func() {
			awsEnv.UnavailableOfferingsCache.MarkUnavailable(ctx, ec2types.InstanceTypeM5Large, "test-zone-1a", karpv1.CapacityTypeOnDemand, map[string]string{"reason": "test"})
			offerings := listOfferings(ctx, nodeClass, "m5.large")
			iced := offerings.Compatible(scheduling.NewLabelRequirements(map[string]string{
				corev1.LabelTopologyZone: "test-zone-1a", karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand,
			}))
			Expect(iced).To(HaveLen(1))
			ExpectOfferingsState(iced, false, true)
			ExpectOfferingsState(offerings.Compatible(scheduling.NewLabelRequirements(map[string]string{
				corev1.LabelTopologyZone: "test-zone-1a", karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeSpot,
			})), true, true)
			Expect(lo.EveryBy(offerings, func(o *corecloudprovider.Offering) bool { return o.Compatible })).To(BeTrue())
		})
		It("should leave an offering in a zone without a NodeClass subnet Compatible", func() {
			nodeClass.Status.Subnets = lo.Filter(nodeClass.Status.Subnets, func(s v1.Subnet, _ int) bool { return s.Zone != "test-zone-1c" })
			offerings := listOfferings(ctx, nodeClass, "m5.large")
			noSubnet := offerings.Compatible(scheduling.NewLabelRequirements(map[string]string{corev1.LabelTopologyZone: "test-zone-1c"}))
			Expect(noSubnet).ToNot(BeEmpty())
			ExpectOfferingsState(noSubnet, false, true)
			Expect(lo.EveryBy(offerings, func(o *corecloudprovider.Offering) bool { return o.Compatible })).To(BeTrue())
		})
	})
	Context("Offering Resolvers", func() {
		It("should call additional resolvers registered via variadic param", func() {
			resolver := &fakeOfferingResolver{
				resourceName: corev1.ResourceName("test.com/extended-slots"),
				slotCount:    4,
			}
			// Create a new provider with the additional resolver
			provider := instancetype.NewDefaultProvider(
				awsEnv.InstanceTypeCache,
				awsEnv.OfferingCache,
				awsEnv.DiscoveredCapacityCache,
				awsEnv.EC2API,
				awsEnv.SubnetProvider,
				awsEnv.PricingProvider,
				awsEnv.CapacityReservationProvider,
				awsEnv.PlacementGroupProvider,
				awsEnv.UnavailableOfferingsCache,
				awsEnv.InstanceTypesResolver,
				awsEnv.ZonalShiftProvider,
				env.Client,
				awsEnv.CELEnvironment,
				resolver,
			)
			Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(provider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			offeringNodeClass := &v1.EC2NodeClass{Status: v1.EC2NodeClassStatus{Subnets: []v1.Subnet{{ID: "subnet-test", Zone: "us-east-1a", ZoneID: "use1-az1"}}}}
			offeringNodeClass.StatusConditions().SetTrue(status.ConditionReady)
			instanceTypes, err := provider.List(ctx, offeringNodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())
			Expect(resolver.called).To(BeTrue(), "additional resolver should be called during List")

			// Verify at least one instance type has offerings with the extended resource override
			extendedResource := corev1.ResourceName("test.com/extended-slots")
			Expect(lo.SomeBy(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return lo.SomeBy(it.Offerings, func(o *corecloudprovider.Offering) bool {
					qty, exists := o.CapacityOverride[extendedResource]
					return exists && qty.Value() == 4
				})
			})).To(BeTrue(), "expected at least one offering with CapacityOverride from the registered resolver")
		})
		It("should carry Available and Compatible onto each of a partition placement group's offerings", func() {
			offerings := corecloudprovider.Offerings{
				{
					Requirements: scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand, corev1.LabelTopologyZone: "test-zone-1a"}),
					Available:    false,
				},
				{
					Requirements: scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeSpot, corev1.LabelTopologyZone: "test-zone-1a"}),
					Available:    false,
					Compatible:   true,
				},
			}
			pg := &placementgroup.PlacementGroup{ID: "pg-1", Strategy: placementgroup.StrategyPartition, PartitionCount: 2}
			expanded := (&offering.PlacementGroupResolver{}).ResolveOfferings(ctx, nil, offerings, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)
			Expect(expanded).To(HaveLen(4))
			for _, o := range expanded {
				Expect(o.Available).To(BeFalse())
				Expect(o.Compatible).To(Equal(o.CapacityType() == karpv1.CapacityTypeSpot))
			}
		})
		It("should return the same offerings for the same input for a partition placement group", func() {
			offerings := corecloudprovider.Offerings{
				{Requirements: scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand, corev1.LabelTopologyZone: "test-zone-1a"}), Available: true},
				{Requirements: scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeSpot, corev1.LabelTopologyZone: "test-zone-1a"}), Available: true},
			}
			resolver := &offering.PlacementGroupResolver{}
			pg := &placementgroup.PlacementGroup{ID: "pg-1", Strategy: placementgroup.StrategyPartition, PartitionCount: 3}
			first := resolver.ResolveOfferings(ctx, nil, offerings, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)
			second := resolver.ResolveOfferings(ctx, nil, offerings, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)
			Expect(second).To(HaveLen(6))
			for i := range first {
				Expect(second[i]).To(BeIdenticalTo(first[i]))
			}

			wider := resolver.ResolveOfferings(ctx, nil, offerings, ec2types.InstanceTypeInfo{}, nil, nil, nil, &placementgroup.PlacementGroup{ID: "pg-2", Strategy: placementgroup.StrategyPartition, PartitionCount: 4}, nil)
			Expect(wider).To(HaveLen(8))
			Expect(lo.Uniq(lo.Map(wider, func(o *corecloudprovider.Offering, _ int) string {
				return o.Requirements.Get(v1.LabelPlacementGroupPartition).Any()
			}))).To(HaveLen(4))
		})
		It("should rebuild a reserved offering's partition placement group copies on every call", func() {
			offerings := corecloudprovider.Offerings{
				{Requirements: scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeReserved, corev1.LabelTopologyZone: "test-zone-1a"}), Available: true},
			}
			resolver := &offering.PlacementGroupResolver{}
			pg := &placementgroup.PlacementGroup{ID: "pg-1", Strategy: placementgroup.StrategyPartition, PartitionCount: 2}
			first := resolver.ResolveOfferings(ctx, nil, offerings, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)
			second := resolver.ResolveOfferings(ctx, nil, offerings, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)
			Expect(second).To(HaveLen(2))
			for i := range first {
				Expect(second[i]).ToNot(BeIdenticalTo(first[i]))
			}
		})
		It("should return the same partition placement group copies to concurrent callers that all miss", func() {
			offerings := corecloudprovider.Offerings{
				{Requirements: scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand, corev1.LabelTopologyZone: "test-zone-1a"}), Available: true},
				{Requirements: scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeSpot, corev1.LabelTopologyZone: "test-zone-1a"}), Available: true},
			}
			resolver := &offering.PlacementGroupResolver{}
			pg := &placementgroup.PlacementGroup{ID: "pg-1", Strategy: placementgroup.StrategyPartition, PartitionCount: 3}
			results := make([]corecloudprovider.Offerings, 64)
			var wg sync.WaitGroup
			for i := range results {
				wg.Add(1)
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					results[i] = resolver.ResolveOfferings(ctx, nil, offerings, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)
				}()
			}
			wg.Wait()
			for _, result := range results {
				Expect(result).To(HaveLen(6))
				for i := range result {
					Expect(result[i]).To(BeIdenticalTo(results[0][i]))
				}
			}
		})
		It("should build new partition placement group copies when the source offering is rebuilt", func() {
			reqs := scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand, corev1.LabelTopologyZone: "test-zone-1a"})
			resolver := &offering.PlacementGroupResolver{}
			pg := &placementgroup.PlacementGroup{ID: "pg-1", Strategy: placementgroup.StrategyPartition, PartitionCount: 2}
			source := &corecloudprovider.Offering{Requirements: reqs, Available: true}
			first := resolver.ResolveOfferings(ctx, nil, corecloudprovider.Offerings{source}, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)
			// the base resolver replaces an offering rather than mutating it, e.g. when it becomes unavailable
			rebuilt := &corecloudprovider.Offering{Requirements: reqs, Available: false}
			second := resolver.ResolveOfferings(ctx, nil, corecloudprovider.Offerings{rebuilt}, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)
			Expect(second).To(HaveLen(2))
			for i := range second {
				Expect(second[i]).ToNot(BeIdenticalTo(first[i]))
				Expect(second[i].Available).To(BeFalse())
				Expect(first[i].Available).To(BeTrue())
			}
		})
		It("should release an offering's partition placement group copies once the offering is collected", func() {
			resolver := &offering.PlacementGroupResolver{}
			pg := &placementgroup.PlacementGroup{ID: "pg-1", Strategy: placementgroup.StrategyPartition, PartitionCount: 2}
			copied := func() weak.Pointer[corecloudprovider.Offering] {
				source := &corecloudprovider.Offering{Requirements: scheduling.NewLabelRequirements(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand, corev1.LabelTopologyZone: "test-zone-1a"}), Available: true}
				copied := weak.Make(resolver.ResolveOfferings(ctx, nil, corecloudprovider.Offerings{source}, ec2types.InstanceTypeInfo{}, nil, nil, nil, pg, nil)[0])
				// only the resolver holds the copy now, and it keeps it for as long as the source is alive
				runtime.GC()
				Expect(copied.Value()).ToNot(BeNil())
				runtime.KeepAlive(source)
				return copied
			}()
			// if a copy pointed back to its source, the source would never be freed and this would time out
			Eventually(func() bool {
				runtime.GC()
				return copied.Value() == nil
			}).WithTimeout(10 * time.Second).WithPolling(20 * time.Millisecond).Should(BeTrue())
		})
		It("should return the same requirements and offerings across List calls for a partition placement group NodeClass", func() {
			awsEnv.EC2API.DescribePlacementGroupsOutput.Set(&ec2.DescribePlacementGroupsOutput{
				PlacementGroups: []ec2types.PlacementGroup{{
					GroupId:        lo.ToPtr("pg-partition456"),
					GroupName:      lo.ToPtr("my-partition-pg"),
					State:          ec2types.PlacementGroupStateAvailable,
					Strategy:       ec2types.PlacementStrategyPartition,
					PartitionCount: lo.ToPtr[int32](7),
				}},
			})
			nodeClass.Spec.PlacementGroupSelector = &v1.PlacementGroupSelector{Name: lo.ToPtr("my-partition-pg")}
			ExpectApplied(ctx, env.Client, nodeClass)
			first, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			second, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			Expect(second).To(HaveLen(len(first)))
			partitioned := 0
			for i := range first {
				Expect(second[i].Name).To(Equal(first[i].Name))
				Expect(reflect.ValueOf(second[i].Requirements).Pointer()).To(Equal(reflect.ValueOf(first[i].Requirements).Pointer()), "%s requirements were rebuilt", first[i].Name)
				for j, o := range first[i].Offerings {
					if o.CapacityType() == karpv1.CapacityTypeReserved {
						continue
					}
					Expect(second[i].Offerings[j]).To(BeIdenticalTo(o), "%s offering %d was rebuilt", first[i].Name, j)
					if o.Requirements.Has(v1.LabelPlacementGroupPartition) {
						partitioned++
					}
				}
			}
			Expect(partitioned).ToNot(BeZero())
		})
	})
	Context("Undecodable Kubelet Configuration", func() {
		// An undecodable spec.kubelet is refused rather than answered from defaults. Substituting defaults
		// would have Karpenter compute allocatable and pod capacity from values the user never set, so pods
		// would be packed onto nodes that can't hold them and the node Karpenter asked for would stop
		// matching the one it gets -- both silently. ValidateKubeletConfig rejects such a config first, so
		// the user already has the reason on the EC2NodeClass; this is what keeps it from being acted on
		// anyway in the meantime.
		BeforeEach(func() {
			// clusterDNS is a list, so a bare string decodes against the upstream kubelet type's field but
			// not into ParsedKubeletConfig.
			nodeClass.Spec.Kubelet = v1.KubeletConfiguration{"clusterDNS": v1.JSONValue("10.0.0.10")}
		})
		It("should fail List rather than resolve instance types from defaults", func() {
			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(MatchError(ContainSubstring("parsing spec.kubelet")))
			Expect(instanceTypes).To(BeNil(), "instance types resolved from defaults would misreport allocatable for every pod scheduled against them")
		})
		It("should fail Get rather than resolve an instance type from defaults", func() {
			instanceType, err := awsEnv.InstanceTypesProvider.Get(ctx, nodeClass, "m5.large")
			Expect(err).To(MatchError(ContainSubstring("parsing spec.kubelet")))
			Expect(instanceType).To(BeNil())
		})
		It("should resolve normally once the configuration is corrected", func() {
			_, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(HaveOccurred())
			// The failure must not be cached or otherwise sticky: fixing the config has to be enough.
			nodeClass.Spec.Kubelet = v1.KubeletConfiguration{"clusterDNS": v1.JSONValue([]string{"10.0.0.10"})}
			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())
		})
	})
	Context("Resolver Exclusions", func() {
		// A resolver returning a nil instance type with no error is declining to offer that instance type at all.
		// Unlike a resolution failure, that must not fail the whole List - otherwise a resolver that excludes any
		// instance type takes the entire catalog down with it.
		It("should skip an excluded instance type and return the rest from List", func() {
			provider := newProviderWithResolver(&excludingResolver{
				delegate:  awsEnv.InstanceTypesResolver,
				excludeOn: "m5.large",
			})
			Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(provider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := provider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())
			Expect(lo.SomeBy(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m5.large"
			})).To(BeFalse(), "an excluded instance type must not be listed")
			Expect(lo.SomeBy(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m5.xlarge"
			})).To(BeTrue(), "excluding one instance type must not drop the others")
		})
		It("should report a failed lookup from Get for an excluded instance type", func() {
			provider := newProviderWithResolver(&excludingResolver{
				delegate:  awsEnv.InstanceTypesResolver,
				excludeOn: "m5.large",
			})
			Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(provider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			// Get reports the exclusion as an error rather than returning a nil instance type, since it injects
			// offerings into the result and its callers dereference it.
			instanceType, err := provider.Get(ctx, nodeClass, "m5.large")
			Expect(err).To(MatchError(ContainSubstring("failed to generate instance type m5.large")))
			Expect(instanceType).To(BeNil())
		})
	})
	Context("Resolution Failures", func() {
		// A resolution failure for a single instance type will fail the whole List call.
		var newProviderWithFailingResolver func(resolver instancetype.Resolver) *instancetype.DefaultProvider
		BeforeEach(func() {
			newProviderWithFailingResolver = func(resolver instancetype.Resolver) *instancetype.DefaultProvider {
				return instancetype.NewDefaultProvider(
					awsEnv.InstanceTypeCache,
					awsEnv.OfferingCache,
					awsEnv.DiscoveredCapacityCache,
					awsEnv.EC2API,
					awsEnv.SubnetProvider,
					awsEnv.PricingProvider,
					awsEnv.CapacityReservationProvider,
					awsEnv.PlacementGroupProvider,
					awsEnv.UnavailableOfferingsCache,
					resolver,
					awsEnv.ZonalShiftProvider,
					env.Client,
					awsEnv.CELEnvironment,
				)
			}
		})
		It("should propagate a per-instance-type resolution failure out of List", func() {
			provider := newProviderWithFailingResolver(&failingResolver{
				delegate:    awsEnv.InstanceTypesResolver,
				failOn:      "m5.large",
				failureText: "evaluating kubeReserved expression for instance type m5.large",
			})
			Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(provider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := provider.List(ctx, nodeClass)
			Expect(err).To(MatchError(ContainSubstring("evaluating kubeReserved expression for instance type m5.large")))
			Expect(instanceTypes).To(BeNil(), "a resolution failure must not return a partial instance type list")
		})
		It("should not cache a partial instance type list when resolution fails", func() {
			resolver := &failingResolver{
				delegate:    awsEnv.InstanceTypesResolver,
				failOn:      "m5.large",
				failureText: "evaluating kubeReserved expression for instance type m5.large",
			}
			provider := newProviderWithFailingResolver(resolver)
			Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(provider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			_, err := provider.List(ctx, nodeClass)
			Expect(err).To(HaveOccurred())

			// Once the underlying failure clears, List must return the full set rather than serving a
			// truncated list cached by the failed call.
			resolver.failOn = ""
			instanceTypes, err := provider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(lo.SomeBy(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m5.large"
			})).To(BeTrue(), "m5.large must be present once resolution succeeds")
		})
		It("should return the full instance type list when every instance type resolves", func() {
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
			expected, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(expected).ToNot(BeEmpty())

			provider := newProviderWithFailingResolver(&failingResolver{
				delegate: awsEnv.InstanceTypesResolver,
				failOn:   "",
			})
			Expect(provider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(provider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := provider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).To(HaveLen(len(expected)), "a resolver that never fails must not drop any instance type")
		})
		// These exercise the real DefaultResolver rather than the stub above. Validation normally rejects a
		// NodeClass whose maxPods expression can't be resolved before it reaches resolution, but resolution
		// can't rely on that (e.g. an instance type discovered after the validation pass), so it has to fail
		// rather than quietly substitute the AMI family default.
		DescribeTable("should fail resolution when the maxPods expression can't be resolved",
			func(maxPods string) {
				// Expressions are only resolved when the NodeClassCEL gate is on.
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
					FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
				}))
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(map[string]interface{}{"maxPods": maxPods})
				Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

				instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).To(MatchError(ContainSubstring("resolving maxPods")))
				Expect(instanceTypes).To(BeNil())
			},
			Entry("a negative result", "0 - 1"),
			Entry("a result above math.MaxInt32", fmt.Sprintf("%d + 1", int64(math.MaxInt32))),
			Entry("a runtime evaluation error", "1 / (vcpus - vcpus)"),
		)
		It("should resolve maxPods from an expression when it evaluates in range", func() {
			// Expressions are only resolved when the NodeClassCEL gate is on.
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(map[string]interface{}{"maxPods": "min(110, vcpus * 8)"})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m5.large"
			})
			Expect(ok).To(BeTrue())
			// m5.large has 2 vCPUs, so min(110, 16) resolves to 16 rather than the AMI family default.
			Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 16))
		})
		It("should size ephemeral-storage per instance type from a volumeSize CEL expression", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
				DeviceName: lo.ToPtr("/dev/xvda"),
				EBS:        &v1.BlockDevice{VolumeSize: lo.ToPtr("vcpus * 50")},
			}}
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			for name, expected := range map[string]string{"m5.large": "100Gi", "m5.xlarge": "200Gi"} {
				it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == name })
				Expect(ok).To(BeTrue(), name)
				Expect(it.Capacity.StorageEphemeral().Cmp(resource.MustParse(expected))).To(Equal(0), name)
			}
		})
		It("should fail resolution when the volumeSize CEL expression evaluates below 1 GiB", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
				DeviceName: lo.ToPtr("/dev/xvda"),
				EBS:        &v1.BlockDevice{VolumeSize: lo.ToPtr("vcpus - vcpus")},
			}}
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			_, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).To(MatchError(ContainSubstring("resolving blockDeviceMappings")))
		})
		It("should fail resolution when the volumeSize CEL expression exceeds the volume type's limit", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			// 16384 GiB is the gp2 cap. vcpus * 100 only exceeds it on the largest instance types (e.g. p5.48xlarge's 192 vCPUs),
			// and stays under the 59000 GiB expression cap on every type, so the volume type's limit is what's hit regardless of
			// the order instance types are validated in.
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
				DeviceName: lo.ToPtr("/dev/xvda"),
				EBS:        &v1.BlockDevice{VolumeSize: lo.ToPtr("vcpus * 100"), VolumeType: lo.ToPtr("gp2")},
			}}
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			err := awsEnv.InstanceTypesProvider.ValidateBlockDeviceMappingExpressions(ctx, nodeClass)
			Expect(err).To(MatchError(ContainSubstring("outside the 1-16384 GiB range supported by gp2 volumes")))
		})
		It("should validate the volumeSize CEL expression against gp2's limit when volumeType is unset", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			// With no volumeType, EC2 picks the type and creates devices not in the AMI as gp2, so a size within gp3's
			// range but above gp2's 16384 GiB cap must be rejected rather than failing at launch.
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
				DeviceName: lo.ToPtr("/dev/xvdb"),
				EBS:        &v1.BlockDevice{VolumeSize: lo.ToPtr("vcpus * 100")},
			}}
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			err := awsEnv.InstanceTypesProvider.ValidateBlockDeviceMappingExpressions(ctx, nodeClass)
			Expect(err).To(MatchError(ContainSubstring("outside the 1-16384 GiB range supported by gp2 volumes")))
		})
		It("should fall back to the default ephemeral-storage when a volumeSize CEL expression is set but the gate is disabled", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(false)},
			}))
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
				DeviceName: lo.ToPtr("/dev/xvda"),
				EBS:        &v1.BlockDevice{VolumeSize: lo.ToPtr("vcpus * 50")},
			}}
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == "m5.large" })
			Expect(ok).To(BeTrue())
			Expect(it.Capacity.StorageEphemeral().Cmp(resource.MustParse("20Gi"))).To(Equal(0))
		})
		It("should use the default maxPods (not the expression result) when the gate is disabled", func() {
			// With the NodeClassCEL gate off, the resolution path must not honor a CEL maxPods expression --
			// it falls back to the AMI family default rather than evaluating it. The validation controller
			// rejects such a NodeClass separately; this guards the resolution path itself so a gate-off
			// cluster never launches nodes configured from an expression the user hasn't opted into.
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(false)},
			}))
			// This expression would evaluate to 7; a gate-off resolution must yield t3.large's default of 35.
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(map[string]interface{}{"maxPods": "7"})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "t3.large"
			})
			Expect(ok).To(BeTrue())
			// t3.large defaults to 35 pods based on its network interfaces.
			Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 35))
		})
		It("should resolve kubeReserved expressions into the instance type's reserved overhead", func() {
			// The failure/gate-off cases above only prove an expression is rejected or dropped. This is the
			// positive path: a kubeReserved CEL expression must resolve per instance type and land in the
			// reserved overhead, which is what actually shrinks the node's allocatable.
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(map[string]interface{}{
				"kubeReserved": map[string]string{
					// m5.large has 2 vCPUs and 8192 MiB: cpu -> 60m (already a 10m multiple), memory ->
					// 8192/100 = 81, rounded up to the next 16Mi -> 96Mi. Static entries in the same map
					// must pass through untouched alongside the resolved expressions.
					string(corev1.ResourceCPU):              "vcpus * 30",
					string(corev1.ResourceMemory):           "memory_mib / 100",
					string(corev1.ResourceEphemeralStorage): "3Gi",
				},
			})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m5.large"
			})
			Expect(ok).To(BeTrue())
			Expect(it.Overhead.KubeReserved.Cpu().String()).To(Equal("60m"))
			Expect(it.Overhead.KubeReserved.Memory().String()).To(Equal("96Mi"))
			Expect(it.Overhead.KubeReserved.StorageEphemeral().String()).To(Equal("3Gi"))
		})
		It("should evaluate a max_pods reference in kubeReserved against the resolved maxPods expression", func() {
			// The resolver evaluates maxPods first and threads its result into the reserved-resource CEL vars,
			// so a kubeReserved expression that references max_pods sees the resolved maxPods -- not the
			// AMI-family default. This ordering is load-bearing (see DefaultResolver.Resolve); assert it here
			// so a reordering that fed the default into reserved expressions would be caught.
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			// m5.large has 2 vCPUs, so maxPods resolves to min(110, 16) = 16. kubeReserved memory is then
			// max_pods * 11 = 176 (already a 16Mi multiple). Were max_pods the AMI-family default rather than
			// the resolved 16, the reserved memory would differ, so 176Mi proves the resolved value was used.
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(map[string]interface{}{
				"maxPods":      "min(110, vcpus * 8)",
				"kubeReserved": map[string]string{string(corev1.ResourceMemory): "max_pods * 11"},
			})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m5.large"
			})
			Expect(ok).To(BeTrue())
			Expect(it.Capacity.Pods().Value()).To(BeNumerically("==", 16))
			Expect(it.Overhead.KubeReserved.Memory().String()).To(Equal("176Mi"))
		})
		It("should resolve systemReserved expressions into the instance type's reserved overhead", func() {
			// systemReserved shares the resolution path with kubeReserved but lands in a different overhead
			// field via a distinct passthrough (systemReservedResources), so it needs its own positive case.
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(map[string]interface{}{
				// m5.large has 2 vCPUs and 8192 MiB: cpu -> 60m (already a 10m multiple), memory ->
				// 8192/100 = 81, rounded up to the next 16Mi -> 96Mi.
				"systemReserved": map[string]string{
					string(corev1.ResourceCPU):    "vcpus * 30",
					string(corev1.ResourceMemory): "memory_mib / 100",
				},
			})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

			instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool {
				return it.Name == "m5.large"
			})
			Expect(ok).To(BeTrue())
			Expect(it.Overhead.SystemReserved.Cpu().String()).To(Equal("60m"))
			Expect(it.Overhead.SystemReserved.Memory().String()).To(Equal("96Mi"))
		})
	})

})

func ExpectSameInstanceTypeLists(instanceTypesLists ...[]*corecloudprovider.InstanceType) {
	GinkgoHelper()

	for _, itList := range instanceTypesLists {
		sort.Slice(itList, func(x int, y int) bool {
			return itList[x].Name < itList[y].Name
		})
	}
	for x := range instanceTypesLists {
		for y := range instanceTypesLists {
			if x == y {
				continue
			}
			Expect(instanceTypesLists[x]).To(HaveLen(len(instanceTypesLists[y])))
			for i := range instanceTypesLists[x] {
				ExpectIdenticalInstanceTypes(instanceTypesLists[x][i], instanceTypesLists[y][i])
			}
		}
	}
}

func ExpectUniqueInstanceTypeLists(instanceTypesLists ...[]*corecloudprovider.InstanceType) {
	GinkgoHelper()

	for _, itList := range instanceTypesLists {
		sort.Slice(itList, func(x int, y int) bool {
			return itList[x].Name < itList[y].Name
		})
	}
	for x := range instanceTypesLists {
		for y := range instanceTypesLists {
			if x == y {
				continue
			}
			Expect(reflect.DeepEqual(instanceTypesLists[x], instanceTypesLists[y])).To(BeFalse())
		}
	}
}

func ExpectIdenticalInstanceTypes(instanceTypes ...*corecloudprovider.InstanceType) {
	GinkgoHelper()

	for x := range instanceTypes {
		for y := range instanceTypes {
			if x == y {
				continue
			}
			// We have to compare a subset of the instance type fields because we create a new pointer for the instance type each time we call GetInstanceTypes()
			Expect(instanceTypes[x].Name).To(BeIdenticalTo(instanceTypes[y].Name))
			Expect(reflect.ValueOf(instanceTypes[x].Requirements).Pointer()).To(BeIdenticalTo(reflect.ValueOf(instanceTypes[y].Requirements).Pointer()))
			Expect(reflect.ValueOf(instanceTypes[x].Capacity).Pointer()).To(BeIdenticalTo(reflect.ValueOf(instanceTypes[y].Capacity).Pointer()))
			Expect(reflect.ValueOf(instanceTypes[x].Overhead).Pointer()).To(BeIdenticalTo(reflect.ValueOf(instanceTypes[y].Overhead).Pointer()))
		}
	}
}

// generateSpotPricing creates a spot price history output for use in a mock that has all spot offerings discounted by 50%
// vs the on-demand offering.
func generateSpotPricing(cp *cloudprovider.CloudProvider, nodePool *karpv1.NodePool) *ec2.DescribeSpotPriceHistoryOutput {
	rsp := &ec2.DescribeSpotPriceHistoryOutput{}
	instanceTypes, err := cp.GetInstanceTypes(ctx, nodePool)
	awsEnv.InstanceTypesProvider.Reset()
	Expect(err).To(Succeed())
	t := fakeClock.Now()

	for _, it := range instanceTypes {
		instanceType := it
		onDemandPrice := 1.00
		for _, o := range it.Offerings {
			if o.Requirements.Get(karpv1.CapacityTypeLabelKey).Any() == karpv1.CapacityTypeOnDemand {
				onDemandPrice = o.Price
			}
		}
		for _, o := range instanceType.Offerings {
			if o.Requirements.Get(karpv1.CapacityTypeLabelKey).Any() != karpv1.CapacityTypeSpot {
				continue
			}
			zone := o.Requirements.Get(corev1.LabelTopologyZone).Any()
			spotPrice := fmt.Sprintf("%0.3f", onDemandPrice*0.5)
			rsp.SpotPriceHistory = append(rsp.SpotPriceHistory, ec2types.SpotPrice{
				AvailabilityZone: lo.ToPtr(zone),
				InstanceType:     ec2types.InstanceType(instanceType.Name),
				SpotPrice:        lo.ToPtr(spotPrice),
				Timestamp:        lo.ToPtr(t),
			})
		}
	}
	return rsp
}

// maxPodsOf returns the parsed maxPods as the *int32 NewInstanceType takes, dropping a CEL
// expression that only resolves against a specific instance type.
func maxPodsOf(kc *v1.ParsedKubeletConfig) *int32 {
	maxPods, _ := kc.MaxPodsValue()
	return maxPods
}

// fakeOfferingResolver is a test resolver that appends offerings with a CapacityOverride.
type fakeOfferingResolver struct {
	called       bool
	resourceName corev1.ResourceName
	slotCount    int
}

func (r *fakeOfferingResolver) ResolveOfferings(
	_ context.Context,
	_ *corecloudprovider.InstanceType,
	offerings corecloudprovider.Offerings,
	_ ec2types.InstanceTypeInfo,
	_ offering.NodeClass,
	_ sets.Set[string],
	_ sets.Set[string],
	_ *placementgroup.PlacementGroup,
	_ *offering.ResolveContext,
) corecloudprovider.Offerings {
	r.called = true
	baseOfferings := make([]*corecloudprovider.Offering, len(offerings))
	copy(baseOfferings, offerings)
	for _, o := range baseOfferings {
		if len(o.CapacityOverride) > 0 || o.OverheadOverride != nil {
			continue
		}
		offerings = append(offerings, &corecloudprovider.Offering{
			Requirements:     o.Requirements,
			Price:            o.Price,
			Available:        o.Available,
			Compatible:       o.Compatible,
			CapacityOverride: corev1.ResourceList{r.resourceName: *resource.NewQuantity(int64(r.slotCount), resource.DecimalSI)},
		})
	}
	return offerings
}

// newProviderWithResolver builds an instance type provider backed by the given Resolver, sharing the test
// environment's caches and dependencies.
func newProviderWithResolver(resolver instancetype.Resolver) *instancetype.DefaultProvider {
	return instancetype.NewDefaultProvider(
		awsEnv.InstanceTypeCache,
		awsEnv.OfferingCache,
		awsEnv.DiscoveredCapacityCache,
		awsEnv.EC2API,
		awsEnv.SubnetProvider,
		awsEnv.PricingProvider,
		awsEnv.CapacityReservationProvider,
		awsEnv.PlacementGroupProvider,
		awsEnv.UnavailableOfferingsCache,
		resolver,
		awsEnv.ZonalShiftProvider,
		env.Client,
		awsEnv.CELEnvironment,
	)
}

// excludingResolver is a test Resolver that declines to offer a single named instance type, returning a nil
// instance type and no error the way a resolver that filters the catalog (e.g. against an allowlist) does.
// Every other instance type is delegated to the real resolver.
type excludingResolver struct {
	delegate  instancetype.Resolver
	excludeOn ec2types.InstanceType
}

func (r *excludingResolver) CacheKey(nodeClass instancetype.NodeClass) string {
	return r.delegate.CacheKey(nodeClass)
}

func (r *excludingResolver) Resolve(ctx context.Context, info ec2types.InstanceTypeInfo, zones []string, nodeClass instancetype.NodeClass, parsedKubelet *v1.ParsedKubeletConfig) (*corecloudprovider.InstanceType, error) {
	if info.InstanceType == r.excludeOn {
		return nil, nil
	}
	return r.delegate.Resolve(ctx, info, zones, nodeClass, parsedKubelet)
}

// failingResolver is a test Resolver that fails to resolve a single named instance type, standing in for a
// per-instance-type resolution failure such as a kubelet CEL expression that can't be evaluated. Every
// other instance type is delegated to the real resolver so only the targeted failure is exercised.
type failingResolver struct {
	delegate    instancetype.Resolver
	failOn      ec2types.InstanceType
	failureText string
}

func (r *failingResolver) CacheKey(nodeClass instancetype.NodeClass) string {
	return r.delegate.CacheKey(nodeClass)
}

func (r *failingResolver) Resolve(ctx context.Context, info ec2types.InstanceTypeInfo, zones []string, nodeClass instancetype.NodeClass, parsedKubelet *v1.ParsedKubeletConfig) (*corecloudprovider.InstanceType, error) {
	if info.InstanceType == r.failOn {
		return nil, fmt.Errorf("%s", r.failureText)
	}
	return r.delegate.Resolve(ctx, info, zones, nodeClass, parsedKubelet)
}

// panickingResolver is a test Resolver that panics for a single named EC2NodeClass
type panickingResolver struct {
	instancetype.Resolver
	panicOn string
}

// CacheKey includes the name so that otherwise identical EC2NodeClasses don't share a cached result
func (r *panickingResolver) CacheKey(nodeClass instancetype.NodeClass) string {
	return nodeClass.GetName() + r.Resolver.CacheKey(nodeClass)
}

func (r *panickingResolver) Resolve(ctx context.Context, info ec2types.InstanceTypeInfo, zones []string, nodeClass instancetype.NodeClass, parsedKubelet *v1.ParsedKubeletConfig) (*corecloudprovider.InstanceType, error) {
	if nodeClass.GetName() == r.panicOn {
		panic("test panic")
	}
	return r.Resolver.Resolve(ctx, info, zones, nodeClass, parsedKubelet)
}

// countingResolver counts Resolve calls so tests can assert how many times instance types are built
type countingResolver struct {
	instancetype.Resolver
	calls atomic.Int64
}

func (r *countingResolver) Resolve(ctx context.Context, info ec2types.InstanceTypeInfo, zones []string, nodeClass instancetype.NodeClass, parsedKubelet *v1.ParsedKubeletConfig) (*corecloudprovider.InstanceType, error) {
	r.calls.Add(1)
	return r.Resolver.Resolve(ctx, info, zones, nodeClass, parsedKubelet)
}

// ExpectOfferingsState asserts every offering's Available and Compatible. NodeClass-incompatible offerings are listed with
// Available=false and Compatible=false; cloud-API-derived unavailability is Available=false and Compatible=true.
func ExpectOfferingsState(offerings corecloudprovider.Offerings, available, compatible bool) {
	GinkgoHelper()
	Expect(offerings).ToNot(BeEmpty())
	for _, o := range offerings {
		Expect(o.Available).To(Equal(available), "offering %s", o.Requirements)
		Expect(o.Compatible).To(Equal(compatible), "offering %s", o.Requirements)
	}
}

func listOfferings(ctx context.Context, nodeClass *v1.EC2NodeClass, name string) corecloudprovider.Offerings {
	GinkgoHelper()
	instanceTypes, err := awsEnv.InstanceTypesProvider.List(ctx, nodeClass)
	Expect(err).ToNot(HaveOccurred())
	it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == name })
	Expect(ok).To(BeTrue(), "instance type %s should be listed", name)
	return it.Offerings
}
