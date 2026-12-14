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

package cloudprovider_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	"github.com/awslabs/operatorpkg/object"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	clock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"dario.cat/mergo"
	"github.com/aws/smithy-go"
	opstatus "github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	"github.com/aws/karpenter-provider-aws/pkg/cloudprovider/registrationhooks"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/nodeclass"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/drametadata"
	"github.com/aws/karpenter-provider-aws/pkg/providers/efadra"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancestatus"
	"github.com/aws/karpenter-provider-aws/pkg/providers/nvidiadra"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/metrics"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/overlay"
	corecontrollers "sigs.k8s.io/karpenter/pkg/controllers"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/lifecycle"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/state/prediction"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/pkg/test/schedulingproperties"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var stop context.CancelFunc
var env *coretest.Environment
var awsEnv *test.Environment
var prov *provisioning.Provisioner
var cloudProvider *cloudprovider.CloudProvider
var cluster *state.Cluster
var fakeClock *clock.FakeClock
var recorder events.Recorder
var testCABundle = lo.ToPtr("test-ca-bundle")

func TestAWS(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "cloudProvider/AWS")
}

var _ = BeforeSuite(func() {
	env = coretest.NewEnvironment(
		coretest.WithCRDs(test.DisableCapacityReservationIDValidation(test.RemoveNodeClassTagValidation(apis.CRDs))...),
		coretest.WithCRDs(v1alpha1.CRDs...),
		coretest.WithFieldIndexers(coretest.NodePoolNodeClassRefFieldIndexer(ctx), coretest.NodeProviderIDFieldIndexer(ctx)),
	)
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true)}}))
	ctx = options.ToContext(ctx, test.Options())
	ctx, stop = context.WithCancel(ctx)
	awsEnv = test.NewEnvironment(ctx, env)
	fakeClock = clock.NewFakeClock(time.Now())
	recorder = events.NewRecorder(&record.FakeRecorder{})
	cloudProvider = cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, recorder,
		env.Client, awsEnv.AMIProvider, awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.InstanceTypeStore, lo.ToPtr("test-ca-bundle"), cloudprovider.WithClock(fakeClock))
	cluster = state.NewCluster(fakeClock, env.Client, cloudProvider)
	prov = provisioning.NewProvisioner(env.Client, recorder, cloudProvider, cluster, fakeClock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client), prediction.NewStore(env.Client))
})

var _ = AfterSuite(func() {
	stop()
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

var _ = Describe("CloudProvider", func() {
	var nodeClass *v1.EC2NodeClass
	var nodePool *karpv1.NodePool
	var nodeClaim *karpv1.NodeClaim
	var _ = BeforeEach(func() {
		nodeClass = test.EC2NodeClass(
			v1.EC2NodeClass{
				Status: v1.EC2NodeClassStatus{
					InstanceProfile: "test-profile",
					SecurityGroups: []v1.SecurityGroup{
						{
							ID:   "sg-test1",
							Name: "securityGroup-test1",
						},
						{
							ID:   "sg-test2",
							Name: "securityGroup-test2",
						},
						{
							ID:   "sg-test3",
							Name: "securityGroup-test3",
						},
					},
					Subnets: []v1.Subnet{
						{
							ID:     "subnet-test1",
							Zone:   "test-zone-1a",
							ZoneID: "tstz1-1a",
						},
						{
							ID:     "subnet-test2",
							Zone:   "test-zone-1b",
							ZoneID: "tstz1-1b",
						},
						{
							ID:     "subnet-test3",
							Zone:   "test-zone-1c",
							ZoneID: "tstz1-1c",
						},
					},
				},
			},
		)
		nodeClass.StatusConditions().SetTrue(opstatus.ConditionReady)
		nodePool = coretest.NodePool(karpv1.NodePool{
			Spec: karpv1.NodePoolSpec{
				Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
							{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}},
						},
					},
				},
			},
		})
		nodeClaim = coretest.NodeClaim(karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
			},
			Spec: karpv1.NodeClaimSpec{
				NodeClassRef: &karpv1.NodeClassReference{
					Group: object.GVK(nodeClass).Group,
					Kind:  object.GVK(nodeClass).Kind,
					Name:  nodeClass.Name,
				},
				Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
					{
						Key:      karpv1.CapacityTypeLabelKey,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{karpv1.CapacityTypeOnDemand},
					},
				},
			},
		})
		_, err := awsEnv.SubnetProvider.List(ctx, nodeClass) // Hydrate the subnet cache
		Expect(err).To(BeNil())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

		// Configure default AMIs so we discover AMIs with the correct requirements in the NodeClass status controller
		awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{
			Images: []ec2types.Image{
				{
					Name:         aws.String("amd64-ami"),
					ImageId:      aws.String("amd64-ami-id"),
					CreationDate: aws.String(time.Time{}.Format(time.RFC3339)),
					Architecture: "x86_64",
					State:        ec2types.ImageStateAvailable,
				},
				{
					Name:         aws.String("arm64-ami"),
					ImageId:      aws.String("arm64-ami-id"),
					CreationDate: aws.String(time.Time{}.Add(time.Minute).Format(time.RFC3339)),
					Architecture: "arm64",
					State:        ec2types.ImageStateAvailable,
				},
				{
					Name:         aws.String("amd64-nvidia-ami"),
					ImageId:      aws.String("amd64-nvidia-ami-id"),
					CreationDate: aws.String(time.Time{}.Add(2 * time.Minute).Format(time.RFC3339)),
					Architecture: "x86_64",
					State:        ec2types.ImageStateAvailable,
				},
			},
		})
		version := awsEnv.VersionProvider.Get(ctx)
		awsEnv.SSMAPI.Parameters = map[string]string{
			fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2023/x86_64/standard/recommended/image_id", version): "amd64-ami-id",
			fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2023/x86_64/nvidia/recommended/image_id", version):   "amd64-nvidia-ami-id",
			fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2023/arm64/standard/recommended/image_id", version):  "arm64-ami-id",
		}
	})
	It("should not proceed with instance creation if NodeClass is unknown", func() {
		nodeClass.StatusConditions().SetUnknown(opstatus.ConditionReady)
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		_, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsNodeClassNotReadyError(err)).To(BeFalse())
	})
	It("should return NodeClassNotReady error on creation if NodeClass is not ready", func() {
		nodeClass.StatusConditions().SetFalse(opstatus.ConditionReady, "NodeClassNotReady", "NodeClass not ready")
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		_, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsNodeClassNotReadyError(err)).To(BeTrue())
	})
	It("should return NodeClassNotReady error on creation if NodeClass tag validation fails", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		nodeClass.Spec.Tags = map[string]string{"kubernetes.io/cluster/thewrongcluster": "owned"}
		ExpectApplied(ctx, env.Client, nodeClass)
		_, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsNodeClassNotReadyError(err)).To(BeTrue())
	})
	It("should return NodeClassNotReady error when observed generation doesn't match", func() {
		nodeClass.Generation = 2
		nodeClass.StatusConditions().SetTrue(opstatus.ConditionReady)
		nodeClass.StatusConditions().Get(opstatus.ConditionReady).ObservedGeneration = 1
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		_, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsNodeClassNotReadyError(err)).To(BeTrue())
	})
	It("should return an ICE error when there are no instance types to launch", func() {
		// Specify no instance types and expect to receive a capacity error
		nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"test-instance-type"},
			},
		}
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(cloudProviderNodeClaim).To(BeNil())
	})
	It("should set ImageID in the status field of the nodeClaim", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).To(BeNil())
		Expect(cloudProviderNodeClaim).ToNot(BeNil())
		Expect(cloudProviderNodeClaim.Status.ImageID).ToNot(BeEmpty())
	})
	It("should return availability zone ID as a label on the nodeClaim", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).ToNot(HaveOccurred())
		Expect(cloudProviderNodeClaim).ToNot(BeNil())
		zone, ok := cloudProviderNodeClaim.GetLabels()[corev1.LabelTopologyZone]
		Expect(ok).To(BeTrue())
		zoneID, ok := cloudProviderNodeClaim.GetLabels()[v1.LabelTopologyZoneID]
		Expect(ok).To(BeTrue())
		subnet, ok := lo.Find(nodeClass.Status.Subnets, func(s v1.Subnet) bool {
			return s.Zone == zone
		})
		Expect(ok).To(BeTrue())
		Expect(zoneID).To(Equal(subnet.ZoneID))
	})
	It("should expect a strict set of annotation keys", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).To(BeNil())
		Expect(cloudProviderNodeClaim).ToNot(BeNil())
		Expect(len(lo.Keys(cloudProviderNodeClaim.Annotations))).To(BeNumerically("==", 3))
		Expect(lo.Keys(cloudProviderNodeClaim.Annotations)).To(ContainElements(v1.AnnotationEC2NodeClassHash, v1.AnnotationEC2NodeClassHashVersion, v1.AnnotationInstanceProfile))
		Expect(cloudProviderNodeClaim.Annotations[v1.AnnotationInstanceProfile]).To(Equal(nodeClass.Status.InstanceProfile))
	})
	It("should return NodeClass Hash on the nodeClaim", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).To(BeNil())
		Expect(cloudProviderNodeClaim).ToNot(BeNil())
		_, ok := cloudProviderNodeClaim.Annotations[v1.AnnotationEC2NodeClassHash]
		Expect(ok).To(BeTrue())
	})
	It("should return NodeClass Hash Version on the nodeClaim", func() {
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
		cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).To(BeNil())
		Expect(cloudProviderNodeClaim).ToNot(BeNil())
		v, ok := cloudProviderNodeClaim.Annotations[v1.AnnotationEC2NodeClassHashVersion]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(v1.EC2NodeClassHashVersion))
	})
	Context("Likely Incorrect Requirements", func() {
		var eventRecorder *coretest.EventRecorder
		var provider *cloudprovider.CloudProvider
		BeforeEach(func() {
			eventRecorder = coretest.NewEventRecorder()
			provider = cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, eventRecorder, env.Client, awsEnv.AMIProvider,
				awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.InstanceTypeStore,
				lo.ToPtr("test-ca-bundle"))
		})
		DescribeTable("should warn when a requirement uses a managed node group label",
			func(key string, operator corev1.NodeSelectorOperator, hint string, values ...string) {
				nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements,
					karpv1.NodeSelectorRequirementWithMinValues{Key: key, Operator: operator, Values: values})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				_, err := provider.GetInstanceTypes(ctx, nodePool)
				Expect(err).ToNot(HaveOccurred())
				Expect(eventRecorder.Calls("LikelyIncorrectRequirement")).To(Equal(1))
				Expect(eventRecorder.DetectedEvent(fmt.Sprintf("Karpenter doesn't use requirement %q to choose instances, it only sets it as a node label. %s", key, hint))).To(BeTrue())
			},
			Entry("eks.amazonaws.com/capacityType In", "eks.amazonaws.com/capacityType", corev1.NodeSelectorOpIn,
				`Use requirement "karpenter.sh/capacity-type" instead`, "ON_DEMAND", "SPOT"),
			Entry("eks.amazonaws.com/capacityType NotIn", "eks.amazonaws.com/capacityType", corev1.NodeSelectorOpNotIn,
				`Use requirement "karpenter.sh/capacity-type" instead`, "SPOT"),
			Entry("eks.amazonaws.com/capacityType Exists", "eks.amazonaws.com/capacityType", corev1.NodeSelectorOpExists,
				`Use requirement "karpenter.sh/capacity-type" instead`),
			Entry("eks.amazonaws.com/nodegroup In", "eks.amazonaws.com/nodegroup", corev1.NodeSelectorOpIn,
				`To target this NodePool, select on the "karpenter.sh/nodepool" node label from your pods instead`, "my-nodegroup"),
		)
		It("should not warn for DoesNotExist on a managed node group label", func() {
			nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements,
				karpv1.NodeSelectorRequirementWithMinValues{Key: "eks.amazonaws.com/capacityType", Operator: corev1.NodeSelectorOpDoesNotExist},
				karpv1.NodeSelectorRequirementWithMinValues{Key: "eks.amazonaws.com/nodegroup", Operator: corev1.NodeSelectorOpDoesNotExist})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			_, err := provider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			Expect(eventRecorder.Calls("LikelyIncorrectRequirement")).To(Equal(0))
		})
		It("should warn even when the NodeClass can't be resolved", func() {
			nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements,
				karpv1.NodeSelectorRequirementWithMinValues{Key: "eks.amazonaws.com/capacityType", Operator: corev1.NodeSelectorOpIn, Values: []string{"SPOT"}})
			ExpectApplied(ctx, env.Client, nodePool)
			_, err := provider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			Expect(eventRecorder.Calls("LikelyIncorrectRequirement")).To(Equal(1))
		})
		It("should not warn for karpenter.sh/capacity-type or custom labels", func() {
			nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements,
				karpv1.NodeSelectorRequirementWithMinValues{Key: "example.com/team", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			_, err := provider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			Expect(eventRecorder.Calls("LikelyIncorrectRequirement")).To(Equal(0))
		})
	})
	Context("Legacy RepairPolicies", func() {
		newCloudProvider := func(opts ...cloudprovider.Option) *cloudprovider.CloudProvider {
			return cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, recorder, env.Client, awsEnv.AMIProvider,
				awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.InstanceTypeStore,
				lo.ToPtr("test-ca-bundle"), opts...)
		}
		It("should return the 1.14 repair policies with WithLegacyRepairPolicies", func() {
			replace := func(conditionType corev1.NodeConditionType, status corev1.ConditionStatus, toleration time.Duration) corecloudprovider.RepairPolicy {
				return corecloudprovider.RepairPolicy{ConditionType: conditionType, ConditionStatus: status, TolerationDuration: toleration, Action: corecloudprovider.Replace}
			}
			Expect(newCloudProvider(cloudprovider.WithLegacyRepairPolicies(true)).RepairPolicies()).To(Equal([]corecloudprovider.RepairPolicy{
				replace(corev1.NodeReady, corev1.ConditionFalse, 30*time.Minute),
				replace(corev1.NodeReady, corev1.ConditionUnknown, 30*time.Minute),
				replace("AcceleratedHardwareReady", corev1.ConditionFalse, 10*time.Minute),
				replace("StorageReady", corev1.ConditionFalse, 30*time.Minute),
				replace("NetworkingReady", corev1.ConditionFalse, 30*time.Minute),
				replace("KernelReady", corev1.ConditionFalse, 30*time.Minute),
				replace("ContainerRuntimeReady", corev1.ConditionFalse, 30*time.Minute),
			}))
		})
		It("should return the default repair policies without WithLegacyRepairPolicies", func() {
			Expect(newCloudProvider(cloudprovider.WithLegacyRepairPolicies(false)).RepairPolicies()).To(Equal(cloudProvider.RepairPolicies()))
			Expect(newCloudProvider().RepairPolicies()).To(Equal(cloudProvider.RepairPolicies()))
			Expect(newCloudProvider(cloudprovider.WithRebootForRepair(true)).RepairPolicies()).To(ContainElement(HaveField("Action", corecloudprovider.Reboot)))
		})
	})
	// Core validates RepairPolicies at startup, so this repeats main.go's wiring to catch a stricter contract before e2e
	Context("Startup", func() {
		DescribeTable("should build the core controllers from the AWS repair policies",
			func(legacyNodeRepair, rebootForRepair bool) {
				startupCtx := coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{
					LegacyNodeRepair: lo.ToPtr(legacyNodeRepair),
					// The e2e install's gates, minus prediction: building the VPA controller mutates the global scheme and races envtest
					FeatureGates: coretest.FeatureGates{NodeRepair: lo.ToPtr(true), NodeOverlay: lo.ToPtr(true), StaticCapacity: lo.ToPtr(true),
						CapacityBuffer: lo.ToPtr(true)},
					// Observability controllers register metrics on construction, which can only happen once per process
					DisableClusterStateObservability: lo.ToPtr(true),
				}))
				awsCloudProvider := cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, recorder, env.Client, awsEnv.AMIProvider,
					awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.InstanceTypeStore,
					testCABundle, cloudprovider.WithLegacyRepairPolicies(legacyNodeRepair), cloudprovider.WithRebootForRepair(rebootForRepair))
				overlayUndecoratedCloudProvider := metrics.Decorate(awsCloudProvider)
				startupCloudProvider := overlay.Decorate(overlayUndecoratedCloudProvider, env.Client, awsEnv.InstanceTypeStore)

				matcher, err := health.NewRepairPolicyMatcher(startupCtx, startupCloudProvider)
				Expect(err).ToNot(HaveOccurred())
				Expect(matcher == nil).To(Equal(legacyNodeRepair))

				// Only used for event recorders, never started
				mgr, err := manager.New(env.Config, manager.Options{Scheme: env.Client.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}})
				Expect(err).ToNot(HaveOccurred())
				startupCluster := state.NewCluster(fakeClock, env.Client, startupCloudProvider, state.WithRepairPolicyMatcher(matcher))
				Expect(corecontrollers.NewControllers(startupCtx, mgr, fakeClock, env.Client, recorder, startupCloudProvider,
					overlayUndecoratedCloudProvider, startupCluster, awsEnv.InstanceTypeStore, prediction.NewStore(env.Client),
					corecontrollers.WithRegistrationHook(registrationhooks.NewPlacementGroupRegistrationHook(awsEnv.InstanceProvider)))).ToNot(BeEmpty())
			},
			Entry("node repair", false, false),
			Entry("node repair with RebootForRepair", false, true),
			Entry("legacy node repair", true, false),
			Entry("legacy node repair with RebootForRepair", true, true),
		)
	})
	Context("RepairPolicies", func() {
		var matcher *health.RepairPolicyMatcher
		newMatcher := func(rebootForRepair bool) *health.RepairPolicyMatcher {
			provider := cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, recorder, env.Client, awsEnv.AMIProvider,
				awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.InstanceTypeStore,
				lo.ToPtr("test-ca-bundle"), cloudprovider.WithRebootForRepair(rebootForRepair))
			repairCtx := coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{NodeRepair: lo.ToPtr(true)}}))
			m, err := health.NewRepairPolicyMatcher(repairCtx, provider)
			Expect(err).ToNot(HaveOccurred())
			Expect(m).ToNot(BeNil())
			return m
		}
		BeforeEach(func() {
			matcher = newMatcher(true)
		})
		// evaluate returns the repair result for a Node that has carried the condition for the elapsed duration.
		evaluate := func(conditionType corev1.NodeConditionType, status corev1.ConditionStatus, reason string, elapsed time.Duration) health.RepairResult {
			now := fakeClock.Now()
			node := coretest.Node()
			node.Status.Conditions = []corev1.NodeCondition{{
				Type:               conditionType,
				Status:             status,
				Reason:             reason,
				LastTransitionTime: metav1.NewTime(now.Add(-elapsed)),
			}}
			return health.Resolve(matcher.Match(node), now, time.Time{})
		}
		It("should bound the drain of every policy", func() {
			for _, policy := range cloudProvider.RepairPolicies() {
				Expect(policy.TerminationGracePeriod).ToNot(BeNil(), "%s=%s", policy.ConditionType, policy.ConditionStatus)
			}
		})
		DescribeTable("should resolve AcceleratedHardwareReady by reason",
			func(reason string, elapsed time.Duration, action corecloudprovider.DisruptionAction, terminationGracePeriod time.Duration, fallback bool) {
				result := evaluate("AcceleratedHardwareReady", corev1.ConditionFalse, reason, elapsed)
				Expect(result.Action).To(Equal(action))
				if action == "" {
					return
				}
				Expect(lo.FromPtr(result.TerminationGracePeriod)).To(Equal(terminationGracePeriod))
				Expect(result.Fallback).To(Equal(fallback))
			},
			Entry("reboot-clearable XID within toleration", "NvidiaXID48Error", 9*time.Minute, corecloudprovider.DisruptionAction(""), time.Duration(0), false),
			Entry("reboot-clearable XID", "NvidiaXID48Error", 10*time.Minute, corecloudprovider.Reboot, 5*time.Minute, false),
			Entry("reboot-clearable XID past the fallback toleration", "NvidiaXID158Error", 31*time.Minute, corecloudprovider.Reboot, 5*time.Minute, false),
			Entry("reboot-clearable XID119", "NvidiaXID119Error", 10*time.Minute, corecloudprovider.Reboot, 5*time.Minute, false),
			Entry("reboot-clearable XID120", "NvidiaXID120Error", 10*time.Minute, corecloudprovider.Reboot, 5*time.Minute, false),
			Entry("unresponsive driver", "NvidiaDriverUnresponsive", 10*time.Minute, corecloudprovider.Reboot, 5*time.Minute, false),
			Entry("Fabric Manager not started", "FabricManagerNotStarted", 10*time.Minute, corecloudprovider.Reboot, 5*time.Minute, false),
			Entry("fatal XID", "NvidiaXID79Error", 10*time.Minute, corecloudprovider.Replace, 5*time.Minute, false),
			Entry("fatal XID142", "NvidiaXID142Error", 10*time.Minute, corecloudprovider.Replace, 5*time.Minute, false),
			Entry("fatal XID151", "NvidiaXID151Error", 10*time.Minute, corecloudprovider.Replace, 5*time.Minute, false),
			Entry("well-known XID without a family", "NvidiaXID13Error", 10*time.Minute, corecloudprovider.Replace, 10*time.Minute, true),
			Entry("non-XID GPU fault within toleration", "NvidiaDoubleBitError", 9*time.Minute, corecloudprovider.DisruptionAction(""), time.Duration(0), false),
			Entry("non-XID GPU fault", "NvidiaDoubleBitError", 10*time.Minute, corecloudprovider.Replace, 10*time.Minute, true),
			Entry("DCGM fault", "DCGMDiagnosticFailure", 24*365*time.Hour, corecloudprovider.DisruptionAction(""), time.Duration(0), false),
			Entry("DCGM fault naming a fatal XID", "DCGMXID79Error", 10*time.Minute, corecloudprovider.Replace, 5*time.Minute, false),
		)
		DescribeTable("should resolve AcceleratedHardwareReady=Unknown by reason",
			func(reason string, action corecloudprovider.DisruptionAction, fallback bool) {
				Expect(evaluate("AcceleratedHardwareReady", corev1.ConditionUnknown, reason, 9*time.Minute).Action).To(BeEmpty())
				result := evaluate("AcceleratedHardwareReady", corev1.ConditionUnknown, reason, 10*time.Minute)
				Expect(result.Action).To(Equal(action))
				Expect(result.Fallback).To(Equal(fallback))
			},
			Entry("reboot-clearable XID", "NvidiaXID48Error", corecloudprovider.Reboot, false),
			Entry("unresponsive driver", "NvidiaDriverUnresponsive", corecloudprovider.Reboot, false),
			Entry("Fabric Manager not started", "FabricManagerNotStarted", corecloudprovider.Reboot, false),
			Entry("fatal XID", "NvidiaXID79Error", corecloudprovider.Replace, false),
			Entry("non-XID GPU fault", "NvidiaDoubleBitError", corecloudprovider.Replace, true),
			Entry("DCGM fault", "DCGMDiagnosticFailure", corecloudprovider.DisruptionAction(""), false),
		)
		It("should replace reboot-clearable XIDs on the same timing without RebootForRepair", func() {
			matcher = newMatcher(false)
			Expect(evaluate("AcceleratedHardwareReady", corev1.ConditionFalse, "NvidiaXID48Error", 9*time.Minute).Action).To(BeEmpty())
			result := evaluate("AcceleratedHardwareReady", corev1.ConditionFalse, "NvidiaXID48Error", 10*time.Minute)
			Expect(result.Action).To(Equal(corecloudprovider.Replace))
			Expect(lo.FromPtr(result.TerminationGracePeriod)).To(Equal(5 * time.Minute))
			Expect(result.Fallback).To(BeFalse())
		})
		It("should not select reboot for any policy without RebootForRepair", func() {
			for _, policy := range cloudProvider.RepairPolicies() {
				Expect(policy.Action).To(Equal(corecloudprovider.Replace), "%s=%s %s", policy.ConditionType, policy.ConditionStatus, policy.ReasonRegex)
			}
		})
		DescribeTable("should replace other supported conditions after 30m",
			func(conditionType corev1.NodeConditionType, status corev1.ConditionStatus) {
				Expect(evaluate(conditionType, status, "AnyReason", 29*time.Minute).Action).To(BeEmpty())
				result := evaluate(conditionType, status, "AnyReason", 30*time.Minute)
				Expect(result.Action).To(Equal(corecloudprovider.Replace))
				Expect(lo.FromPtr(result.TerminationGracePeriod)).To(Equal(10 * time.Minute))
				Expect(result.Fallback).To(BeFalse())
			},
			Entry("Ready=False", corev1.NodeReady, corev1.ConditionFalse),
			Entry("Ready=Unknown", corev1.NodeReady, corev1.ConditionUnknown),
			Entry("StorageReady=False", corev1.NodeConditionType("StorageReady"), corev1.ConditionFalse),
			Entry("NetworkingReady=False", corev1.NodeConditionType("NetworkingReady"), corev1.ConditionFalse),
			Entry("KernelReady=False", corev1.NodeConditionType("KernelReady"), corev1.ConditionFalse),
			Entry("ContainerRuntimeReady=False", corev1.NodeConditionType("ContainerRuntimeReady"), corev1.ConditionFalse),
			Entry("StorageReady=Unknown", corev1.NodeConditionType("StorageReady"), corev1.ConditionUnknown),
			Entry("NetworkingReady=Unknown", corev1.NodeConditionType("NetworkingReady"), corev1.ConditionUnknown),
			Entry("KernelReady=Unknown", corev1.NodeConditionType("KernelReady"), corev1.ConditionUnknown),
			Entry("ContainerRuntimeReady=Unknown", corev1.NodeConditionType("ContainerRuntimeReady"), corev1.ConditionUnknown),
		)
		DescribeTable("should replace nodes that fail EC2 reachability checks after 2m",
			func(reason string) {
				Expect(evaluate(instancestatus.ConditionTypeEC2StatusReady, corev1.ConditionFalse, reason, 2*time.Minute-time.Second).Action).To(BeEmpty())
				result := evaluate(instancestatus.ConditionTypeEC2StatusReady, corev1.ConditionFalse, reason, 2*time.Minute)
				Expect(result.Action).To(Equal(corecloudprovider.Replace))
				Expect(lo.FromPtr(result.TerminationGracePeriod)).To(Equal(5 * time.Minute))
				Expect(result.Fallback).To(BeFalse())
			},
			Entry("instance status", instancestatus.ReasonInstanceReachabilityFailed),
			Entry("system status", instancestatus.ReasonSystemReachabilityFailed),
		)
		It("should not repair nodes that pass EC2 reachability checks", func() {
			Expect(evaluate(instancestatus.ConditionTypeEC2StatusReady, corev1.ConditionTrue, instancestatus.ReasonNoImpairmentReported, time.Hour).Action).To(BeEmpty())
		})
		It("should ignore unsupported conditions", func() {
			Expect(evaluate(corev1.NodeDiskPressure, corev1.ConditionTrue, "", time.Hour).Action).To(BeEmpty())
		})
	})
	Context("Reboot", func() {
		It("should reboot the instance via ec2:RebootInstances", func() {
			instance := test.EC2Instance()
			id := aws.ToString(instance.InstanceId)
			awsEnv.EC2API.Instances.Store(id, instance)
			nodeClaim.Status.ProviderID = fake.ProviderID(id)
			Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).To(Succeed())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(1))
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Pop().InstanceIds).To(ConsistOf(id))
		})
		It("should propagate an error when RebootInstances fails", func() {
			instance := test.EC2Instance()
			awsEnv.EC2API.Instances.Store(aws.ToString(instance.InstanceId), instance)
			nodeClaim.Status.ProviderID = fake.ProviderID(aws.ToString(instance.InstanceId))
			awsEnv.EC2API.RebootInstancesBehavior.Error.Set(fmt.Errorf("throttled"))
			err := cloudProvider.Reboot(ctx, nodeClaim, "op-1")
			Expect(err).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
		})
		It("should fail the reboot for good when the controller isn't allowed to reboot", func() {
			instance := test.EC2Instance()
			awsEnv.EC2API.Instances.Store(aws.ToString(instance.InstanceId), instance)
			nodeClaim.Status.ProviderID = fake.ProviderID(aws.ToString(instance.InstanceId))
			awsEnv.EC2API.RebootInstancesBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"})
			Expect(corecloudprovider.IsNodeRebootFailedError(cloudProvider.Reboot(ctx, nodeClaim, "op-1"))).To(BeTrue())
		})
		It("should return NodeClaimNotFound without rebooting when the instance is gone", func() {
			nodeClaim.Status.ProviderID = fake.ProviderID(fake.InstanceID())
			err := cloudProvider.Reboot(ctx, nodeClaim, "op-1")
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should return NodeClaimNotFound when the instance disappears before RebootInstances", func() {
			instance := test.EC2Instance()
			awsEnv.EC2API.Instances.Store(aws.ToString(instance.InstanceId), instance)
			nodeClaim.Status.ProviderID = fake.ProviderID(aws.ToString(instance.InstanceId))
			awsEnv.EC2API.RebootInstancesBehavior.Error.Set(&smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"})
			err := cloudProvider.Reboot(ctx, nodeClaim, "op-1")
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
		})
		It("should return an error for an unparseable provider id", func() {
			nodeClaim.Status.ProviderID = "not-a-valid-provider-id"
			Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).ToNot(Succeed())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
	})
	Context("DynamicResources", func() {
		// allTemplates flattens an instance type's dynamic resource sets into their templates, in set order.
		allTemplates := func(it *corecloudprovider.InstanceType) []*corecloudprovider.ResourceSliceTemplate {
			return lo.FlatMap(it.DynamicResources, func(set *corecloudprovider.DynamicResources, _ int) []*corecloudprovider.ResourceSliceTemplate {
				return set.ResourceSliceTemplates
			})
		}
		BeforeEach(func() {
			// Every spec here needs both switches: an AWS driver gate to contribute templates at all, and the
			// core option to stop ignoring DRA. The specs that assert nothing is populated flip one back.
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{
				DRANVIDIAGPU: lo.ToPtr(true),
				DRAEFA:       lo.ToPtr(true),
			}}))
		})
		It("should populate DynamicResources from every DRA driver that applies", func() {
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())

			// Driven off the metadata rather than a hard-coded instance type, so this keeps asserting the
			// merge as the scraped instance types change. Counted, so it can't pass vacuously if the fake
			// instance types and the scraped metadata stop overlapping.
			var merged int
			for _, it := range instanceTypes {
				gpu, hasGPU := drametadata.GPUMetadataByInstanceType[it.Name]
				efa, hasEFA := drametadata.EFAMetadataByInstanceType[it.Name]
				if !hasGPU && !hasEFA {
					Expect(allTemplates(it)).To(BeEmpty(), it.Name)
					Expect(it.AttributeBindings).To(BeEmpty(), it.Name)
					continue
				}
				drivers := lo.Map(allTemplates(it), func(t *corecloudprovider.ResourceSliceTemplate, _ int) string {
					return t.Driver.Value()
				})
				expected := []string{}
				if hasGPU {
					expected = append(expected, nvidiadra.DriverName)
				}
				if hasEFA {
					expected = append(expected, efadra.DriverName)
				}
				Expect(drivers).To(ConsistOf(expected), it.Name)

				// Each driver's devices survive the merge intact.
				for _, template := range allTemplates(it) {
					switch template.Driver.Value() {
					case nvidiadra.DriverName:
						Expect(template.Devices).To(HaveLen(gpu.Count), it.Name)
					case efadra.DriverName:
						Expect(template.Devices).To(HaveLen(efa.Count), it.Name)
					}
				}
				// Only nvidia contributes bindings, one per runtime-only attribute.
				Expect(it.AttributeBindings).To(HaveLen(lo.Ternary(hasGPU, 2, 0)), it.Name)
				if hasGPU && hasEFA {
					merged++
				}
			}
			Expect(merged).To(BeNumerically(">", 0), "no fake instance type carries both GPU and EFA metadata, so the merge is untested")
		})
		It("should publish one unscoped set per driver, in NVIDIA then EFA order", func() {
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			var checked int
			for _, it := range instanceTypes {
				_, hasGPU := drametadata.GPUMetadataByInstanceType[it.Name]
				_, hasEFA := drametadata.EFAMetadataByInstanceType[it.Name]
				expected := []string{}
				if hasGPU {
					expected = append(expected, nvidiadra.DriverName)
				}
				if hasEFA {
					expected = append(expected, efadra.DriverName)
				}
				Expect(it.DynamicResources).To(HaveLen(len(expected)), it.Name)
				for i, set := range it.DynamicResources {
					// Unscoped: every offering publishes every driver's devices, as before sets were scoped.
					Expect(set.Requirements).To(BeEmpty(), it.Name)
					Expect(set.ResourceSliceTemplates).To(HaveLen(1), it.Name)
					Expect(set.ResourceSliceTemplates[0].Driver.Value()).To(Equal(expected[i]), it.Name)
				}
				// The parity with the per-driver providers: the same templates and bindings they resolve.
				if hasGPU {
					resolved := nvidiadra.NewDefaultProvider().ResolveDynamicResources(ctx, []*corecloudprovider.InstanceType{it}, nil)[it.Name]
					Expect(it.DynamicResources[0].ResourceSliceTemplates).To(Equal(resolved.Set.ResourceSliceTemplates), it.Name)
					Expect(it.AttributeBindings).To(Equal(resolved.AttributeBindings), it.Name)
					checked++
				}
				if hasEFA {
					resolved := efadra.NewDefaultProvider().ResolveDynamicResources(ctx, []*corecloudprovider.InstanceType{it})[it.Name]
					Expect(it.DynamicResources[len(it.DynamicResources)-1].ResourceSliceTemplates).To(Equal(resolved.Set.ResourceSliceTemplates), it.Name)
				}
			}
			Expect(checked).To(BeNumerically(">", 0))
		})
		It("should publish no counter sets, since MIG partitions are out of scope", func() {
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			for _, it := range instanceTypes {
				for _, template := range allTemplates(it) {
					Expect(template.SharedCounters).To(BeEmpty(), it.Name)
					for _, device := range template.Devices {
						Expect(device.ConsumesCounters).To(BeEmpty(), it.Name)
					}
				}
			}
		})
		It("should mark GPUs shareable from the consumable capacity annotation", func() {
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
				v1.AnnotationNVIDIAConsumableCapacity: "4",
			})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == "g6.12xlarge" })
			Expect(ok).To(BeTrue())
			nvidia, ok := lo.Find(allTemplates(it), func(t *corecloudprovider.ResourceSliceTemplate) bool {
				return t.Driver.Value() == nvidiadra.DriverName
			})
			Expect(ok).To(BeTrue())
			Expect(nvidia.Devices).ToNot(BeEmpty())
			for _, device := range nvidia.Devices {
				Expect(device.AllowMultipleAllocations).To(BeTrue())
				Expect(device.Capacity).To(HaveKey(nvidiadra.CapacityShares))
			}
		})
		It("should fall back to unshared GPUs for an invalid consumable capacity annotation", func() {
			// The nodeclass validation reconciler rejects the value and blocks launch, so this only has to
			// avoid over-packing in the meantime: no sharing, rather than a guess at the driver's mode.
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
				v1.AnnotationNVIDIAConsumableCapacity: "sometimes",
			})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			it, ok := lo.Find(instanceTypes, func(it *corecloudprovider.InstanceType) bool { return it.Name == "g6.12xlarge" })
			Expect(ok).To(BeTrue())
			nvidia, ok := lo.Find(allTemplates(it), func(t *corecloudprovider.ResourceSliceTemplate) bool {
				return t.Driver.Value() == nvidiadra.DriverName
			})
			Expect(ok).To(BeTrue())
			Expect(nvidia.Devices).ToNot(BeEmpty())
			for _, device := range nvidia.Devices {
				Expect(device.AllowMultipleAllocations).To(BeFalse())
				Expect(device.Capacity).ToNot(HaveKey(nvidiadra.CapacityShares))
			}
		})
		It("should not leak one NodeClass's sharing mode into another's instance types", func() {
			// populateDynamicResources writes DynamicResources in place. That is only safe because
			// offering.InjectOfferings allocates a fresh *InstanceType per List call, so each call owns what it
			// writes -- the instance type cache itself is not keyed on the annotation, and InjectOfferings only
			// carries forward what the cached instance type holds, which populateDynamicResources never touches. The pointer assertion below is what pins that invariant: if
			// List ever hands back a shared or forward-copied struct, in-place writes start leaking and
			// this fails here rather than in a user's scheduling decision.
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			plain, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			plainGPU, ok := lo.Find(plain, func(it *corecloudprovider.InstanceType) bool { return it.Name == "g6.12xlarge" })
			Expect(ok).To(BeTrue())

			nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
				v1.AnnotationNVIDIAConsumableCapacity: "memory",
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			shared, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			sharedGPU, ok := lo.Find(shared, func(it *corecloudprovider.InstanceType) bool { return it.Name == "g6.12xlarge" })
			Expect(ok).To(BeTrue())

			// Distinct objects per call: the property that makes the in-place write safe.
			Expect(plainGPU).ToNot(BeIdenticalTo(sharedGPU))

			// The second call is shareable; the first must still not be.
			sharedTemplate, _ := lo.Find(allTemplates(sharedGPU), func(t *corecloudprovider.ResourceSliceTemplate) bool {
				return t.Driver.Value() == nvidiadra.DriverName
			})
			Expect(sharedTemplate.Devices[0].AllowMultipleAllocations).To(BeTrue())
			plainTemplate, _ := lo.Find(allTemplates(plainGPU), func(t *corecloudprovider.ResourceSliceTemplate) bool {
				return t.Driver.Value() == nvidiadra.DriverName
			})
			Expect(plainTemplate.Devices[0].AllowMultipleAllocations).To(BeFalse())
		})
		// driversByInstanceType resolves the instance types and returns the set of DRA drivers each one
		// carries a template for.
		driversByInstanceType := func() map[string][]string {
			GinkgoHelper()
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())
			return lo.SliceToMap(instanceTypes, func(it *corecloudprovider.InstanceType) (string, []string) {
				return it.Name, lo.Map(allTemplates(it), func(t *corecloudprovider.ResourceSliceTemplate, _ int) string {
					return t.Driver.Value()
				})
			})
		}
		It("should only populate NVIDIA templates when only the DRANVIDIAGPU gate is enabled", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{DRANVIDIAGPU: lo.ToPtr(true)}}))
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			drivers := driversByInstanceType()
			// g6.12xlarge carries both GPU and EFA metadata, so it's the type that tells the gates apart.
			Expect(drivers["g6.12xlarge"]).To(ConsistOf(nvidiadra.DriverName))
			for name, d := range drivers {
				Expect(d).ToNot(ContainElement(efadra.DriverName), name)
			}
		})
		It("should only populate dra.net templates when only the DRAEFA gate is enabled", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{DRAEFA: lo.ToPtr(true)}}))
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			drivers := driversByInstanceType()
			Expect(drivers["g6.12xlarge"]).To(ConsistOf(efadra.DriverName))
			for name, d := range drivers {
				Expect(d).ToNot(ContainElement(nvidiadra.DriverName), name)
			}
			// Only the NVIDIA driver contributes attribute bindings, so none survive with it gated off.
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			for _, it := range instanceTypes {
				Expect(it.AttributeBindings).To(BeEmpty(), it.Name)
			}
		})
		It("should not populate DynamicResources when every DRA feature gate is disabled", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{
				DRANVIDIAGPU: lo.ToPtr(false),
				DRAEFA:       lo.ToPtr(false),
			}}))
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(false)}))
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())
			for _, it := range instanceTypes {
				Expect(allTemplates(it)).To(BeEmpty())
			}
		})
		It("should not populate DynamicResources when DRA requests are ignored", func() {
			ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{IgnoreDRARequests: lo.ToPtr(true)}))
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			Expect(instanceTypes).ToNot(BeEmpty())
			for _, it := range instanceTypes {
				Expect(allTemplates(it)).To(BeEmpty())
			}
		})
	})
	Context("EC2 Context", func() {
		contextID := "context-1234"
		It("should set context on the CreateFleet request if specified on the NodePool", func() {
			nodeClass.Spec.Context = aws.String(contextID)
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(aws.ToString(createFleetInput.Context)).To(Equal(contextID))
		})
		It("should not set context on the CreateFleet request when min values are relaxed even if specified on the NodePool", func() {
			nodeClass.Spec.Context = aws.String(contextID)
			nodeClaimWithRelaxedMinValues := nodeClaim.DeepCopy()
			nodeClaimWithRelaxedMinValues.Annotations = lo.Assign(nodeClaimWithRelaxedMinValues.Annotations, map[string]string{karpv1.NodeClaimMinValuesRelaxedAnnotationKey: "true"})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaimWithRelaxedMinValues)
			cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaimWithRelaxedMinValues)
			Expect(err).To(BeNil())
			Expect(cloudProviderNodeClaim).ToNot(BeNil())

			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(aws.ToString(createFleetInput.Context)).To(BeEmpty())
		})
		It("should default to no EC2 Context", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(createFleetInput.Context).To(BeNil())
		})
	})
	Context("MinValues", func() {
		It("CreateFleet input should respect minValues for In operator requirement from NodePool", func() {
			// Create fake InstanceTypes where one instances can fit 2 pods and another one can fit only 1 pod.
			// This specific type of inputs will help us differentiate the scenario we are trying to test where ideally
			// 1 instance launch would have been sufficient to fit the pods and was cheaper but we would launch 2 separate
			// instances to meet the minimum requirement.
			instances := fake.MakeInstances()
			instances, _ = fake.MakeUniqueInstancesAndFamilies(instances, 2)
			instances[0].VCpuInfo = &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(1)}
			instances[1].VCpuInfo = &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(8)}
			awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{InstanceTypes: instances})
			awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{InstanceTypeOfferings: fake.MakeInstanceOfferings(instances)})
			now := time.Now()
			awsEnv.EC2API.DescribeSpotPriceHistoryBehavior.Output.Set(&ec2.DescribeSpotPriceHistoryOutput{
				SpotPriceHistory: []ec2types.SpotPrice{
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     instances[0].InstanceType,
						SpotPrice:        aws.String("0.002"),
						Timestamp:        &now,
					},
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     instances[1].InstanceType,
						SpotPrice:        aws.String("0.003"),
						Timestamp:        &now,
					},
				},
			})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
			Expect(awsEnv.PricingProvider.UpdateSpotPricing(ctx)).To(Succeed())
			instanceNames := lo.Map(instances, func(info ec2types.InstanceTypeInfo, _ int) string { return string(info.InstanceType) })

			// Define NodePool that has minValues on instance-type requirement.
			nodePool = coretest.NodePool(karpv1.NodePool{
				Spec: karpv1.NodePoolSpec{
					Template: karpv1.NodeClaimTemplate{
						Spec: karpv1.NodeClaimTemplateSpec{
							NodeClassRef: &karpv1.NodeClassReference{
								Group: object.GVK(nodeClass).Group,
								Kind:  object.GVK(nodeClass).Kind,
								Name:  nodeClass.Name,
							},
							Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
								{
									Key:      karpv1.CapacityTypeLabelKey,
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{karpv1.CapacityTypeSpot},
								},
								{

									Key:       corev1.LabelInstanceTypeStable,
									Operator:  corev1.NodeSelectorOpIn,
									Values:    instanceNames,
									MinValues: lo.ToPtr(2),
								},
							},
						},
					},
				},
			})

			ExpectApplied(ctx, env.Client, nodePool, nodeClass)

			// 2 pods are created with resources such that both fit together only in one of the 2 InstanceTypes created above.
			pod1 := coretest.UnschedulablePod(
				coretest.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("0.9")},
					},
				})
			pod2 := coretest.UnschedulablePod(
				coretest.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("0.9")},
					},
				})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod1, pod2)

			// Under normal circumstances 1 node would have been created that fits both the pods but
			// here minValue enforces to include both the instances. And since one of the instances can
			// only fit 1 pod, only 1 pod is scheduled to run in the node to be launched by CreateFleet.
			node1 := ExpectScheduled(ctx, env.Client, pod1)
			node2 := ExpectScheduled(ctx, env.Client, pod2)

			// This ensures that the pods are scheduled in 2 different nodes.
			Expect(node1.Name).ToNot(Equal(node2.Name))
			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(2))
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			uniqueInstanceTypes := sets.Set[string]{}
			for _, launchTemplateConfig := range createFleetInput.LaunchTemplateConfigs {
				for _, override := range launchTemplateConfig.Overrides {
					uniqueInstanceTypes.Insert(string(override.InstanceType))
				}
			}
			// This ensures that we have sent the minimum number of requirements defined in the NodePool.
			Expect(len(uniqueInstanceTypes)).To(BeNumerically(">=", 2))
		})
		It("CreateFleet input should respect minValues for Exists Operator in requirement from NodePool", func() {
			// Create fake InstanceTypes where one instances can fit 2 pods and another one can fit only 1 pod.
			instances := fake.MakeInstances()
			instances, _ = fake.MakeUniqueInstancesAndFamilies(instances, 2)
			instances[0].VCpuInfo = &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(1)}
			instances[1].VCpuInfo = &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(8)}
			awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{InstanceTypes: instances})
			awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{InstanceTypeOfferings: fake.MakeInstanceOfferings(instances)})
			now := time.Now()
			awsEnv.EC2API.DescribeSpotPriceHistoryBehavior.Output.Set(&ec2.DescribeSpotPriceHistoryOutput{
				SpotPriceHistory: []ec2types.SpotPrice{
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     instances[0].InstanceType,
						SpotPrice:        aws.String("0.002"),
						Timestamp:        &now,
					},
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     instances[1].InstanceType,
						SpotPrice:        aws.String("0.003"),
						Timestamp:        &now,
					},
				},
			})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
			Expect(awsEnv.PricingProvider.UpdateSpotPricing(ctx)).To(Succeed())
			instanceNames := lo.Map(instances, func(info ec2types.InstanceTypeInfo, _ int) string { return string(info.InstanceType) })

			// Define NodePool that has minValues on instance-type requirement.
			nodePool = coretest.NodePool(karpv1.NodePool{
				Spec: karpv1.NodePoolSpec{
					Template: karpv1.NodeClaimTemplate{
						Spec: karpv1.NodeClaimTemplateSpec{
							NodeClassRef: &karpv1.NodeClassReference{
								Group: object.GVK(nodeClass).Group,
								Kind:  object.GVK(nodeClass).Kind,
								Name:  nodeClass.Name,
							},
							Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
								{
									Key:       corev1.LabelInstanceTypeStable,
									Operator:  corev1.NodeSelectorOpExists,
									MinValues: lo.ToPtr(2),
								},
								{
									Key:       corev1.LabelInstanceTypeStable,
									Operator:  corev1.NodeSelectorOpIn,
									Values:    instanceNames,
									MinValues: lo.ToPtr(1),
								},
							},
						},
					},
				},
			})

			ExpectApplied(ctx, env.Client, nodePool, nodeClass)

			// 2 pods are created with resources such that both fit together only in one of the 2 InstanceTypes created above.
			pod1 := coretest.UnschedulablePod(
				coretest.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("0.9")},
					},
				})
			pod2 := coretest.UnschedulablePod(
				coretest.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("0.9")},
					},
				})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod1, pod2)

			// Under normal circumstances 1 node would have been created that fits both the pods but
			// here minValue enforces to include both the instances. And since one of the instances can
			// only fit 1 pod, only 1 pod is scheduled to run in the node to be launched by CreateFleet.
			node1 := ExpectScheduled(ctx, env.Client, pod1)
			node2 := ExpectScheduled(ctx, env.Client, pod2)

			// This ensures that the pods are scheduled in 2 different nodes.
			Expect(node1.Name).ToNot(Equal(node2.Name))
			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(2))
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			uniqueInstanceTypes := sets.Set[string]{}
			for _, launchTemplateConfig := range createFleetInput.LaunchTemplateConfigs {
				for _, override := range launchTemplateConfig.Overrides {
					uniqueInstanceTypes.Insert(string(override.InstanceType))
				}
			}
			// This ensures that we have sent the minimum number of requirements defined in the NodePool.
			Expect(len(uniqueInstanceTypes)).To(BeNumerically(">=", 2))
		})
		It("CreateFleet input should respect minValues from multiple keys in NodePool", func() {
			// Create fake InstanceTypes where 2 instances can fit 2 pods individually and one can fit only 1 pod.
			instances := fake.MakeInstances()
			uniqInstanceTypes, instanceFamilies := fake.MakeUniqueInstancesAndFamilies(instances, 3)
			uniqInstanceTypes[0].VCpuInfo = &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(1)}
			uniqInstanceTypes[1].VCpuInfo = &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(4)}
			uniqInstanceTypes[2].VCpuInfo = &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(8)}
			awsEnv.EC2API.DescribeInstanceTypesOutput.Set(&ec2.DescribeInstanceTypesOutput{InstanceTypes: uniqInstanceTypes})
			awsEnv.EC2API.DescribeInstanceTypeOfferingsOutput.Set(&ec2.DescribeInstanceTypeOfferingsOutput{InstanceTypeOfferings: fake.MakeInstanceOfferings(uniqInstanceTypes)})
			now := time.Now()
			awsEnv.EC2API.DescribeSpotPriceHistoryBehavior.Output.Set(&ec2.DescribeSpotPriceHistoryOutput{
				SpotPriceHistory: []ec2types.SpotPrice{
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     uniqInstanceTypes[0].InstanceType,
						SpotPrice:        aws.String("0.002"),
						Timestamp:        &now,
					},
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     uniqInstanceTypes[1].InstanceType,
						SpotPrice:        aws.String("0.003"),
						Timestamp:        &now,
					},
					{
						AvailabilityZone: aws.String("test-zone-1a"),
						InstanceType:     uniqInstanceTypes[2].InstanceType,
						SpotPrice:        aws.String("0.004"),
						Timestamp:        &now,
					},
				},
			})
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
			Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
			Expect(awsEnv.PricingProvider.UpdateSpotPricing(ctx)).To(Succeed())
			instanceNames := lo.Map(uniqInstanceTypes, func(info ec2types.InstanceTypeInfo, _ int) string { return string(info.InstanceType) })

			// Define NodePool that has minValues in multiple requirements.
			nodePool = coretest.NodePool(karpv1.NodePool{
				Spec: karpv1.NodePoolSpec{
					Template: karpv1.NodeClaimTemplate{
						Spec: karpv1.NodeClaimTemplateSpec{
							NodeClassRef: &karpv1.NodeClassReference{
								Group: object.GVK(nodeClass).Group,
								Kind:  object.GVK(nodeClass).Kind,
								Name:  nodeClass.Name,
							},
							Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
								{

									Key:      corev1.LabelInstanceTypeStable,
									Operator: corev1.NodeSelectorOpIn,
									Values:   instanceNames,
									// consider at least 2 unique instance types
									MinValues: lo.ToPtr(2),
								},
								{

									Key:      v1.LabelInstanceFamily,
									Operator: corev1.NodeSelectorOpIn,
									Values:   instanceFamilies.UnsortedList(),
									// consider at least 3 unique instance families
									MinValues: lo.ToPtr(3),
								},
							},
						},
					},
				},
			})

			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod1 := coretest.UnschedulablePod(
				coretest.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("0.9")},
					},
				})
			pod2 := coretest.UnschedulablePod(
				coretest.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("0.9")},
					},
				})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod1, pod2)

			// Under normal circumstances 1 node would have been created that fits both the pods but
			// here minValue enforces to include all the 3 instances to satisfy both the instance-type and instance-family requirements.
			// And since one of the instances can only fit 1 pod, only 1 pod is scheduled to run in the node to be launched by CreateFleet.
			node1 := ExpectScheduled(ctx, env.Client, pod1)
			node2 := ExpectScheduled(ctx, env.Client, pod2)
			Expect(node1.Name).ToNot(Equal(node2.Name))
			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(2))
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			uniqueInstanceTypes, uniqueInstanceFamilies := sets.Set[string]{}, sets.Set[string]{}
			for _, launchTemplateConfig := range createFleetInput.LaunchTemplateConfigs {
				for _, override := range launchTemplateConfig.Overrides {
					uniqueInstanceTypes.Insert(string(override.InstanceType))
					uniqueInstanceFamilies.Insert(strings.Split(string(override.InstanceType), ".")[0])
				}
			}
			// Ensure that there are at least minimum number of unique instance types as per the requirement in the CreateFleet request.
			Expect(len(uniqueInstanceTypes)).To(BeNumerically("==", 3))
			// Ensure that there are at least minimum number of unique instance families as per the requirement in the CreateFleet request.
			Expect(len(uniqueInstanceFamilies)).To(BeNumerically("==", 3))
		})
	})
	Context("NodeClaim Drift", func() {
		var armAMIID, amdAMIID string
		var validSecurityGroup string
		var selectedInstanceType *corecloudprovider.InstanceType
		var instance ec2types.Instance
		var validSubnet1 string
		var validSubnet2 string
		BeforeEach(func() {
			armAMIID, amdAMIID = fake.ImageID(), fake.ImageID()
			validSecurityGroup = fake.SecurityGroupID()
			validSubnet1 = fake.SubnetID()
			validSubnet2 = fake.SubnetID()
			awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{
				Images: []ec2types.Image{
					{
						Name:         aws.String(coretest.RandomName()),
						ImageId:      aws.String(armAMIID),
						Architecture: "arm64",
						CreationDate: aws.String("2022-08-15T12:00:00Z"),
						Tags: []ec2types.Tag{
							{
								Key:   aws.String("ami-key-1"),
								Value: aws.String("ami-value-1"),
							},
						},
						State: ec2types.ImageStateAvailable,
					},
					{
						Name:         aws.String(coretest.RandomName()),
						ImageId:      aws.String(amdAMIID),
						Architecture: "x86_64",
						CreationDate: aws.String("2022-08-15T12:00:00Z"),
						Tags: []ec2types.Tag{
							{
								Key:   aws.String("ami-key-2"),
								Value: aws.String("ami-value-2"),
							},
						},
						State: ec2types.ImageStateAvailable,
					},
				},
			})
			awsEnv.EC2API.DescribeSecurityGroupsBehavior.Output.Set(&ec2.DescribeSecurityGroupsOutput{
				SecurityGroups: []ec2types.SecurityGroup{
					{
						GroupId:   aws.String(validSecurityGroup),
						GroupName: aws.String("test-securitygroup"),
						Tags: []ec2types.Tag{
							{
								Key:   aws.String("sg-key"),
								Value: aws.String("sg-value"),
							},
						},
					},
				},
			})
			awsEnv.EC2API.DescribeSubnetsBehavior.Output.Set(&ec2.DescribeSubnetsOutput{
				Subnets: []ec2types.Subnet{
					{
						SubnetId:         aws.String(validSubnet1),
						AvailabilityZone: aws.String("zone-1"),
						Tags: []ec2types.Tag{
							{
								Key:   aws.String("sn-key-1"),
								Value: aws.String("sn-value-1"),
							},
						},
					},
					{
						SubnetId:         aws.String(validSubnet2),
						AvailabilityZone: aws.String("zone-2"),
						Tags: []ec2types.Tag{
							{
								Key:   aws.String("sn-key-2"),
								Value: aws.String("sn-value-2"),
							},
						},
					},
				},
			})
			nodeClass.Status = v1.EC2NodeClassStatus{
				InstanceProfile: "test-profile",
				Subnets: []v1.Subnet{
					{
						ID:   validSubnet1,
						Zone: "zone-1",
					},
					{
						ID:   validSubnet2,
						Zone: "zone-2",
					},
				},
				SecurityGroups: []v1.SecurityGroup{
					{
						ID: validSecurityGroup,
					},
				},
				AMIs: []v1.AMI{
					{
						ID: armAMIID,
						Requirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureArm64}},
						},
					},
					{
						ID: amdAMIID,
						Requirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
						},
					},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			var ok bool
			selectedInstanceType, ok = lo.Find(instanceTypes, func(i *corecloudprovider.InstanceType) bool {
				return i.Requirements.Compatible(scheduling.NewLabelRequirements(map[string]string{
					corev1.LabelArchStable: karpv1.ArchitectureAmd64,
				})) == nil
			})
			Expect(ok).To(BeTrue())

			// Create the instance we want returned from the EC2 API
			instance = ec2types.Instance{
				ImageId:               aws.String(amdAMIID),
				InstanceType:          ec2types.InstanceType(selectedInstanceType.Name),
				SubnetId:              aws.String(validSubnet1),
				SpotInstanceRequestId: aws.String(coretest.RandomName()),
				State: &ec2types.InstanceState{
					Name: ec2types.InstanceStateNameRunning,
				},
				InstanceId: aws.String(fake.InstanceID()),
				Placement: &ec2types.Placement{
					AvailabilityZone: aws.String("test-zone-1a"),
				},
				SecurityGroups: []ec2types.GroupIdentifier{{GroupId: aws.String(validSecurityGroup)}},
			}
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
				Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{instance}}},
			})
			nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
				v1.AnnotationEC2NodeClassHash:        nodeClass.Hash(testCABundle),
				v1.AnnotationEC2NodeClassHashVersion: v1.EC2NodeClassHashVersion,
			})
			nodeClaim.Status.ProviderID = fake.ProviderID(lo.FromPtr(instance.InstanceId))
			nodeClaim.Status.ImageID = amdAMIID
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{
				v1.AnnotationEC2NodeClassHash:        nodeClass.Hash(testCABundle),
				v1.AnnotationEC2NodeClassHashVersion: v1.EC2NodeClassHashVersion,
			})
			nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{corev1.LabelInstanceTypeStable: selectedInstanceType.Name})
		})
		It("should not fail if NodeClass does not exist", func() {
			ExpectDeleted(ctx, env.Client, nodeClass)
			drifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(drifted.Action).To(Equal(corecloudprovider.NoOp))
		})
		It("should not fail if NodePool does not exist", func() {
			ExpectDeleted(ctx, env.Client, nodePool)
			drifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(drifted.Action).To(Equal(corecloudprovider.NoOp))
		})
		It("should return drifted if the AMI is not valid", func() {
			nodeClaim.Status.ImageID = fake.ImageID()
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.AMIDrift}))
		})
		It("should return drifted if there are multiple drift reasons", func() {
			// Instance is a reference to what we return in the GetInstances call
			instance.ImageId = aws.String(fake.ImageID())
			instance.SubnetId = aws.String(fake.SubnetID())
			instance.SecurityGroups = []ec2types.GroupIdentifier{{GroupId: aws.String(fake.SecurityGroupID())}}
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
				Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{instance}}},
			})
			// Assign a fake hash
			nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
				v1.AnnotationEC2NodeClassHash: "abcdefghijkl",
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.NodeClassDrift}))
		})
		It("should return drifted if the subnet is not valid", func() {
			instance.SubnetId = aws.String(fake.SubnetID())
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
				Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{instance}}},
			})
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.SubnetDrift}))
		})
		It("should return an error if subnets are empty", func() {
			awsEnv.SubnetCache.Flush()
			nodeClass.Status.Subnets = []v1.Subnet{}
			ExpectApplied(ctx, env.Client, nodeClass)
			_, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).To(HaveOccurred())
		})
		It("should not return drifted if the NodeClaim is valid", func() {
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
		})
		It("should return an error if the security groups are empty", func() {
			nodeClass.Status.SecurityGroups = []v1.SecurityGroup{}
			ExpectApplied(ctx, env.Client, nodeClass)
			// Instance is a reference to what we return in the GetInstances call
			instance.SecurityGroups = []ec2types.GroupIdentifier{{GroupId: aws.String(fake.SecurityGroupID())}}
			_, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).To(HaveOccurred())
		})
		It("should return drifted if the instance security groups doesn't match the discovered values", func() {
			// Instance is a reference to what we return in the GetInstances call
			instance.SecurityGroups = []ec2types.GroupIdentifier{{GroupId: aws.String(fake.SecurityGroupID())}}
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
				Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{instance}}},
			})
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.SecurityGroupDrift}))
		})
		It("should return drifted if there are more instance security groups present than in the discovered values", func() {
			// Instance is a reference to what we return in the GetInstances call
			instance.SecurityGroups = []ec2types.GroupIdentifier{{GroupId: aws.String(fake.SecurityGroupID())}, {GroupId: aws.String(validSecurityGroup)}}
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
				Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{instance}}},
			})
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.SecurityGroupDrift}))
		})
		It("should return drifted if more security groups are present than instance security groups then discovered from nodeclass", func() {
			nodeClass.Status.SecurityGroups = []v1.SecurityGroup{
				{
					ID:   validSecurityGroup,
					Name: "test-securitygroup",
				},
				{
					ID:   fake.SecurityGroupID(),
					Name: "test-securitygroup",
				},
			}
			ExpectApplied(ctx, env.Client, nodeClass)
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.SecurityGroupDrift}))
		})
		It("should dynamically drift nodeclaims for capacity reservations", func() {
			nodeClass.Status.CapacityReservations = []v1.CapacityReservation{
				{
					AvailabilityZone:      "test-zone-1a",
					ID:                    "cr-foo",
					InstanceMatchCriteria: string(ec2types.InstanceMatchCriteriaTargeted),
					InstanceType:          "m5.large",
					OwnerID:               "012345678901",
					State:                 v1.CapacityReservationStateActive,
					ReservationType:       v1.CapacityReservationTypeDefault,
				},
			}
			setReservationID := func(id string) {
				out := awsEnv.EC2API.DescribeInstancesBehavior.Output.Clone()
				out.Reservations[0].Instances[0].SpotInstanceRequestId = nil
				out.Reservations[0].Instances[0].CapacityReservationId = lo.ToPtr(id)
				out.Reservations[0].Instances[0].CapacityReservationSpecification = &ec2types.CapacityReservationSpecificationResponse{
					CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
				}
				awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(out)
			}
			setReservationID("cr-foo")
			ExpectApplied(ctx, env.Client, nodeClass)
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
			setReservationID("cr-bar")
			awsEnv.InstanceCache.Flush()
			isDrifted, err = cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.CapacityReservationDrift}))
		})
		It("should not drift when capacity reservation falls back to on-demand", func() {
			// Reflect capacity reservation and in the instance
			nodeClass.Status.CapacityReservations = []v1.CapacityReservation{
				{
					AvailabilityZone:      "test-zone-1a",
					ID:                    "cr-foo",
					InstanceMatchCriteria: string(ec2types.InstanceMatchCriteriaTargeted),
					InstanceType:          "m5.large",
					OwnerID:               "012345678901",
					State:                 v1.CapacityReservationStateActive,
					ReservationType:       v1.CapacityReservationTypeDefault,
				},
			}
			out := awsEnv.EC2API.DescribeInstancesBehavior.Output.Clone()
			out.Reservations[0].Instances[0].SpotInstanceRequestId = nil
			out.Reservations[0].Instances[0].CapacityReservationId = lo.ToPtr("cr-foo")
			out.Reservations[0].Instances[0].CapacityReservationSpecification = &ec2types.CapacityReservationSpecificationResponse{
				CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
			}
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(out)
			ExpectApplied(ctx, env.Client, nodeClass)

			// Populate instance cache
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))

			// Remove capacity reservation from NodeClass status and in the instance
			nodeClass.Status.CapacityReservations = []v1.CapacityReservation{}
			ExpectApplied(ctx, env.Client, nodeClass)
			out = awsEnv.EC2API.DescribeInstancesBehavior.Output.Clone()
			out.Reservations[0].Instances[0].SpotInstanceRequestId = nil
			out.Reservations[0].Instances[0].CapacityReservationId = nil
			out.Reservations[0].Instances[0].CapacityReservationSpecification = nil
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(out)

			isDrifted, err = cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
		})
		It("should not return drifted if the security groups match", func() {
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
		})
		It("should error if the NodeClaim doesn't have the instance-type label", func() {
			delete(nodeClaim.Labels, corev1.LabelInstanceTypeStable)
			_, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).To(HaveOccurred())
		})
		It("should error if the NodeClaim's instance type is unknown", func() {
			nodeClaim.Labels[corev1.LabelInstanceTypeStable] = "unknown.large"
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).To(HaveOccurred())
			Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
		})
		It("should map the AMI using the NodeClaim's own instance type", func() {
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			armInstanceType, ok := lo.Find(instanceTypes, func(i *corecloudprovider.InstanceType) bool {
				return i.Requirements.Compatible(scheduling.NewLabelRequirements(map[string]string{
					corev1.LabelArchStable: karpv1.ArchitectureArm64,
				})) == nil
			})
			Expect(ok).To(BeTrue())
			nodeClaim.Labels[corev1.LabelInstanceTypeStable] = armInstanceType.Name

			// An arm64 instance type running the arm64 AMI is not drifted
			nodeClaim.Status.ImageID = armAMIID
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))

			// An arm64 instance type running the amd64 AMI is drifted
			nodeClaim.Status.ImageID = amdAMIID
			isDrifted, err = cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.AMIDrift}))
		})
		It("should error if the NodeClaim doesn't have ImageID", func() {
			nodeClaim.Status.ImageID = ""
			_, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).To(HaveOccurred())
		})
		It("should error drift if NodeClaim doesn't have provider id", func() {
			nodeClaim.Status = karpv1.NodeClaimStatus{}
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).To(HaveOccurred())
			Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
		})
		It("should error if the underlying NodeClaim doesn't exist", func() {
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
				Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{}}},
			})
			_, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).To(HaveOccurred())
		})
		It("should return drifted if the AMI no longer matches the existing NodeClaims instance type", func() {
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyCustom)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: amdAMIID}}
			nodeClass.Status.AMIs = []v1.AMI{
				{
					ID: amdAMIID,
					Requirements: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
					},
				},
			}
			nodeClaim.Status.ImageID = armAMIID
			ExpectApplied(ctx, env.Client, nodeClass)
			isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
			Expect(err).ToNot(HaveOccurred())
			Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.AMIDrift}))
		})
		Context("Static Drift Detection", func() {
			BeforeEach(func() {
				armRequirements := []corev1.NodeSelectorRequirement{
					{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureArm64}},
				}
				amdRequirements := []corev1.NodeSelectorRequirement{
					{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
				}
				nodeClass = &v1.EC2NodeClass{
					ObjectMeta: nodeClass.ObjectMeta,
					Spec: v1.EC2NodeClassSpec{
						SubnetSelectorTerms:        nodeClass.Spec.SubnetSelectorTerms,
						SecurityGroupSelectorTerms: nodeClass.Spec.SecurityGroupSelectorTerms,
						Role:                       nodeClass.Spec.Role,
						UserData:                   lo.ToPtr("Fake Userdata"),
						Tags: map[string]string{
							"fakeKey": "fakeValue",
						},
						Context:            lo.ToPtr("fake-context"),
						DetailedMonitoring: lo.ToPtr(false),
						AMISelectorTerms: []v1.AMISelectorTerm{{
							Alias: "al2023@latest",
						}},
						AssociatePublicIPAddress: lo.ToPtr(false),
						MetadataOptions: &v1.MetadataOptions{
							HTTPEndpoint:            lo.ToPtr("disabled"),
							HTTPProtocolIPv6:        lo.ToPtr("disabled"),
							HTTPPutResponseHopLimit: lo.ToPtr(int64(1)),
							HTTPTokens:              lo.ToPtr("optional"),
						},
						BlockDeviceMappings: []*v1.BlockDeviceMapping{
							{
								DeviceName: lo.ToPtr("fakeName"),
								RootVolume: false,
								EBS: &v1.BlockDevice{
									DeleteOnTermination: lo.ToPtr(false),
									Encrypted:           lo.ToPtr(false),
									IOPS:                lo.ToPtr(int64(0)),
									KMSKeyID:            lo.ToPtr("fakeKMSKeyID"),
									SnapshotID:          lo.ToPtr("fakeSnapshot"),
									Throughput:          lo.ToPtr(int64(0)),
									VolumeSize:          aws.String("2G"),
									VolumeType:          lo.ToPtr("standard"),
								},
							},
						},
					},
					Status: v1.EC2NodeClassStatus{
						InstanceProfile: "test-profile",
						Subnets: []v1.Subnet{
							{
								ID:   validSubnet1,
								Zone: "zone-1",
							},
							{
								ID:   validSubnet2,
								Zone: "zone-2",
							},
						},
						SecurityGroups: []v1.SecurityGroup{
							{
								ID: validSecurityGroup,
							},
						},
						AMIs: []v1.AMI{
							{
								ID:           armAMIID,
								Requirements: armRequirements,
							},
							{
								ID:           amdAMIID,
								Requirements: amdRequirements,
							},
						},
					},
				}
				nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{v1.AnnotationEC2NodeClassHash: nodeClass.Hash(testCABundle)})
				nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.AnnotationEC2NodeClassHash: nodeClass.Hash(testCABundle)})
			})
			DescribeTable("should return drifted if a statically drifted EC2NodeClass.Spec field is updated",
				func(changes v1.EC2NodeClass) {
					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
					Expect(err).NotTo(HaveOccurred())
					Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))

					Expect(mergo.Merge(nodeClass, changes, mergo.WithOverride, mergo.WithSliceDeepCopy)).To(Succeed())
					nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{v1.AnnotationEC2NodeClassHash: nodeClass.Hash(testCABundle)})

					ExpectApplied(ctx, env.Client, nodeClass)
					isDrifted, err = cloudProvider.GetDriftStatus(ctx, nodeClaim)
					Expect(err).NotTo(HaveOccurred())
					Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.NodeClassDrift}))
				},
				Entry("UserData", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{UserData: lo.ToPtr("userdata-test-2")}}),
				Entry("Tags", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{Tags: map[string]string{"keyTag-test-3": "valueTag-test-3"}}}),
				Entry("Context", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{Context: lo.ToPtr("context-2")}}),
				Entry("DetailedMonitoring", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{DetailedMonitoring: aws.Bool(true)}}),
				Entry("InstanceStorePolicy", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{InstanceStorePolicy: lo.ToPtr(v1.InstanceStorePolicyRAID0)}}),
				Entry("AssociatePublicIPAddress", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{AssociatePublicIPAddress: lo.ToPtr(true)}}),
				Entry("MetadataOptions HTTPEndpoint", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{MetadataOptions: &v1.MetadataOptions{HTTPEndpoint: lo.ToPtr("enabled")}}}),
				Entry("MetadataOptions HTTPProtocolIPv6", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{MetadataOptions: &v1.MetadataOptions{HTTPProtocolIPv6: lo.ToPtr("enabled")}}}),
				Entry("MetadataOptions HTTPPutResponseHopLimit", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{MetadataOptions: &v1.MetadataOptions{HTTPPutResponseHopLimit: lo.ToPtr(int64(10))}}}),
				Entry("MetadataOptions HTTPTokens", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{MetadataOptions: &v1.MetadataOptions{HTTPTokens: lo.ToPtr("required")}}}),
				Entry("BlockDeviceMapping DeviceName", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{DeviceName: lo.ToPtr("map-device-test-3")}}}}),
				Entry("BlockDeviceMapping RootVolume", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{RootVolume: true}}}}),
				Entry("BlockDeviceMapping DeleteOnTermination", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{EBS: &v1.BlockDevice{DeleteOnTermination: lo.ToPtr(true)}}}}}),
				Entry("BlockDeviceMapping Encrypted", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{EBS: &v1.BlockDevice{Encrypted: lo.ToPtr(true)}}}}}),
				Entry("BlockDeviceMapping IOPS", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{EBS: &v1.BlockDevice{IOPS: lo.ToPtr(int64(10))}}}}}),
				Entry("BlockDeviceMapping KMSKeyID", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{EBS: &v1.BlockDevice{KMSKeyID: lo.ToPtr("test")}}}}}),
				Entry("BlockDeviceMapping SnapshotID", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{EBS: &v1.BlockDevice{SnapshotID: lo.ToPtr("test")}}}}}),
				Entry("BlockDeviceMapping Throughput", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{EBS: &v1.BlockDevice{Throughput: lo.ToPtr(int64(10))}}}}}),
				Entry("BlockDeviceMapping VolumeType", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{{EBS: &v1.BlockDevice{VolumeType: lo.ToPtr("io1")}}}}}),
			)
			It("should return drifted when updating blockDeviceMapping volumeSize", func() {
				nodeClass.Spec.BlockDeviceMappings[0].EBS.VolumeSize = aws.String("10G")
				nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{v1.AnnotationEC2NodeClassHash: nodeClass.Hash(testCABundle)})

				ExpectApplied(ctx, env.Client, nodeClass)
				isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).NotTo(HaveOccurred())
				Expect(isDrifted).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.NodeClassDrift}))
			})
			DescribeTable("should not return drifted if dynamic fields are updated",
				func(changes v1.EC2NodeClass) {
					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
					Expect(err).NotTo(HaveOccurred())
					Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))

					Expect(mergo.Merge(nodeClass, changes, mergo.WithOverride))
					nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{v1.AnnotationEC2NodeClassHash: nodeClass.Hash(testCABundle)})

					ExpectApplied(ctx, env.Client, nodeClass)
					isDrifted, err = cloudProvider.GetDriftStatus(ctx, nodeClaim)
					Expect(err).NotTo(HaveOccurred())
					Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
				},
				Entry("AMI Drift", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{
					AMIFamily:        lo.ToPtr(v1.AMIFamilyAL2023),
					AMISelectorTerms: []v1.AMISelectorTerm{{Tags: map[string]string{"ami-key-1": "ami-value-1"}}},
				}}),
				Entry("Subnet Drift", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{SubnetSelectorTerms: []v1.SubnetSelectorTerm{{Tags: map[string]string{"sn-key-1": "sn-value-1"}}}}}),
				Entry("SecurityGroup Drift", v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{SecurityGroupSelectorTerms: []v1.SecurityGroupSelectorTerm{{Tags: map[string]string{"sg-key": "sg-value"}}}}}),
			)
			It("should not return drifted if karpenter.k8s.aws/ec2nodeclass-hash annotation is not present on the NodeClaim", func() {
				nodeClaim.Annotations = map[string]string{
					v1.AnnotationEC2NodeClassHashVersion: v1.EC2NodeClassHashVersion,
				}
				nodeClass.Spec.Tags = map[string]string{
					"Test Key": "Test Value",
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).NotTo(HaveOccurred())
				Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
			})
			It("should not return drifted if the NodeClaim's karpenter.k8s.aws/ec2nodeclass-hash-version annotation does not match the EC2NodeClass's", func() {
				nodeClass.Annotations = map[string]string{
					v1.AnnotationEC2NodeClassHash:        "test-hash-111111",
					v1.AnnotationEC2NodeClassHashVersion: "test-hash-version-1",
				}
				nodeClaim.Annotations = map[string]string{
					v1.AnnotationEC2NodeClassHash:        "test-hash-222222",
					v1.AnnotationEC2NodeClassHashVersion: "test-hash-version-2",
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).NotTo(HaveOccurred())
				Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
			})
			It("should not return drifted if karpenter.k8s.aws/ec2nodeclass-hash-version annotation is not present on the NodeClass", func() {
				nodeClass.Annotations = map[string]string{
					v1.AnnotationEC2NodeClassHash: "test-hash-111111",
				}
				nodeClaim.Annotations = map[string]string{
					v1.AnnotationEC2NodeClassHash:        "test-hash-222222",
					v1.AnnotationEC2NodeClassHashVersion: "test-hash-version-2",
				}
				// should trigger drift
				nodeClass.Spec.Tags = map[string]string{
					"Test Key": "Test Value",
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).NotTo(HaveOccurred())
				Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
			})
			It("should not return drifted if karpenter.k8s.aws/ec2nodeclass-hash-version annotation is not present on the NodeClaim", func() {
				nodeClass.Annotations = map[string]string{
					v1.AnnotationEC2NodeClassHash:        "test-hash-111111",
					v1.AnnotationEC2NodeClassHashVersion: "test-hash-version-1",
				}
				nodeClaim.Annotations = map[string]string{
					v1.AnnotationEC2NodeClassHash: "test-hash-222222",
				}
				// should trigger drift
				nodeClass.Spec.Tags = map[string]string{
					"Test Key": "Test Value",
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				isDrifted, err := cloudProvider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).NotTo(HaveOccurred())
				Expect(isDrifted.Action).To(Equal(corecloudprovider.NoOp))
			})
		})
		// storeTask also marks the NodeClaim rebooting, since only a reboot creates a task.
		storeTask := func(imageID string, state ec2types.ReplaceRootVolumeTaskState) {
			awsEnv.EC2API.ReplaceRootVolumeTasks.Store("replacevol-1", ec2types.ReplaceRootVolumeTask{
				ReplaceRootVolumeTaskId: aws.String("replacevol-1"),
				InstanceId:              instance.InstanceId,
				ImageId:                 aws.String(imageID),
				TaskState:               state,
				StartTime:               aws.String(time.Now().UTC().Format(time.RFC3339)),
				Tags:                    []ec2types.Tag{{Key: aws.String("kubernetes.io/cluster/test-cluster"), Value: aws.String("owned")}},
			})
			nodeClaim.StatusConditions().SetTrueWithReason(karpv1.ConditionTypeRebooting, karpv1.RebootReasonIssued, "")
		}
		setInPlaceUpgrade := func(inPlaceUpgrade *v1.InPlaceUpgrade) {
			for i := range nodeClass.Status.AMIs {
				nodeClass.Status.AMIs[i].InPlaceUpgrade = inPlaceUpgrade.DeepCopy()
			}
			ExpectApplied(ctx, env.Client, nodeClass)
		}
		setInstance := func(override ec2types.Instance) {
			instance = test.EC2Instance(instance, override)
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
				Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{instance}}},
			})
		}
		Context("In-place AMI drift", func() {
			var eventRecorder *coretest.EventRecorder
			var provider *cloudprovider.CloudProvider
			var node *corev1.Node
			reboot := corecloudprovider.DriftStatus{Action: corecloudprovider.Reboot, Reason: cloudprovider.AMIDrift}
			replace := corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.AMIDrift}
			expectUnsupportedReason := func(reason string) {
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				if reason == "" {
					Expect(driftStatus).To(Equal(reboot))
					Expect(eventRecorder.Calls("InPlaceUpgradeUnsupported")).To(Equal(0))
					return
				}
				Expect(driftStatus).To(Equal(replace))
				Expect(eventRecorder.Calls("InPlaceUpgradeUnsupported")).To(Equal(1))
				Expect(eventRecorder.DetectedEvent(fmt.Sprintf("Replacing the node instead of its root volume, %s", reason))).To(BeTrue())
			}
			BeforeEach(func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{RebootForDrift: lo.ToPtr(true)}}))
				eventRecorder = coretest.NewEventRecorder()
				provider = cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, eventRecorder, env.Client, awsEnv.AMIProvider,
					awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.InstanceTypeStore,
					lo.ToPtr("test-ca-bundle"), cloudprovider.WithClock(fakeClock))
				nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceRootVolume)
				nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
				nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: armAMIID}, {ID: amdAMIID}}
				setInPlaceUpgrade(&v1.InPlaceUpgrade{Supported: lo.ToPtr(true), LastTransitionTime: metav1.NewTime(fakeClock.Now())})
				setInstance(ec2types.Instance{InstanceType: "m5.large"})
				nodeClaim.Labels[corev1.LabelInstanceTypeStable] = "m5.large"
				nodeClaim.Status.ImageID = fake.ImageID()
				node = coretest.Node(coretest.NodeOptions{ProviderID: nodeClaim.Status.ProviderID})
				ExpectApplied(ctx, env.Client, node)
			})
			It("should not drift a NodeClaim on the EC2NodeClass AMI", func() {
				nodeClaim.Status.ImageID = amdAMIID
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus.Action).To(Equal(corecloudprovider.NoOp))
			})
			It("should reboot a NodeClaim drifted only by its AMI", func() {
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus).To(Equal(reboot))
			})
			It("should replace a NodeClaim drifted only by its AMI without looking up tasks when the RebootForDrift feature gate is disabled", func() {
				ctx = options.ToContext(ctx, test.Options())
				storeTask(amdAMIID, ec2types.ReplaceRootVolumeTaskStateInProgress)
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus).To(Equal(replace))
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			})
			It("should replace a NodeClaim when the controller isn't authorized to replace its root volume with the target AMI", func() {
				setInPlaceUpgrade(&v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: "denied", LastTransitionTime: metav1.NewTime(fakeClock.Now())})
				expectUnsupportedReason(string(v1.InPlaceUpgradeReasonUnauthorized))
			})
			It("should not look up tasks for a NodeClaim that never rebooted", func() {
				storeTask(amdAMIID, ec2types.ReplaceRootVolumeTaskStateSucceeded)
				nodeClaim.Status.Conditions = nil
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus).To(Equal(reboot))
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			})
			It("should replace a NodeClaim drifted only by its AMI when amiDriftPolicy is ReplaceInstance", func() {
				nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceInstance)
				ExpectApplied(ctx, env.Client, nodeClass)
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus).To(Equal(replace))
			})
			It("should replace a NodeClaim drifted by its AMI and its subnet", func() {
				setInstance(ec2types.Instance{SubnetId: aws.String(fake.SubnetID())})
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.SubnetDrift}))
			})
			It("should replace a NodeClaim when its EC2NodeClass is statically drifted", func() {
				nodeClaim.Annotations[v1.AnnotationEC2NodeClassHash] = "other-hash"
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.Replace, Reason: cloudprovider.NodeClassDrift}))
			})
			It("should replace a NodeClaim when the AMI can't be used in place", func() {
				setInPlaceUpgrade(&v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable, LastTransitionTime: metav1.NewTime(fakeClock.Now())})
				expectUnsupportedReason(string(v1.InPlaceUpgradeReasonSnapshotNotReadable))
			})
			It("should replace a NodeClaim when no EC2NodeClass AMI is compatible with its instance type", func() {
				nodeClass.Status.AMIs = lo.Filter(nodeClass.Status.AMIs, func(ami v1.AMI, _ int) bool { return ami.ID == armAMIID })
				ExpectApplied(ctx, env.Client, nodeClass)
				expectUnsupportedReason(cloudprovider.ReasonNoCompatibleAMI)
			})
			It("should return an error until the AMI's in-place upgrade support is computed", func() {
				setInPlaceUpgrade(nil)
				_, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).To(HaveOccurred())
				Expect(corecloudprovider.IsDriftOperationInProgressError(err)).To(BeFalse())
			})
			It("should return an error while the AMI's in-place upgrade support is unknown, then replace the NodeClaim once the timeout passes", func() {
				setInPlaceUpgrade(&v1.InPlaceUpgrade{LastTransitionTime: metav1.NewTime(fakeClock.Now())})
				_, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).To(HaveOccurred())
				Expect(corecloudprovider.IsDriftOperationInProgressError(err)).To(BeFalse())
				Expect(eventRecorder.Calls("InPlaceUpgradeUnsupported")).To(Equal(0))
				fakeClock.Step(cloudprovider.InPlaceUpgradeUnknownTimeout)
				expectUnsupportedReason(cloudprovider.ReasonInPlaceUpgradeUnknown)
			})
			It("should replace a NodeClaim whose node is gone", func() {
				ExpectDeleted(ctx, env.Client, node)
				expectUnsupportedReason(cloudprovider.ReasonNodeNotFound)
			})
			It("should replace a NodeClaim whose instance isn't running", func() {
				setInstance(ec2types.Instance{State: &ec2types.InstanceState{Name: ec2types.InstanceStateNameStopping}})
				expectUnsupportedReason(cloudprovider.ReasonInstanceNotRunning)
			})
			DescribeTable("should check the instance type isn't bare metal",
				func(instanceType ec2types.InstanceType, reason string) {
					setInstance(ec2types.Instance{InstanceType: instanceType})
					expectUnsupportedReason(reason)
				},
				Entry("virtualized", ec2types.InstanceType("m5.large"), ""),
				Entry("bare metal", ec2types.InstanceType("m5.metal"), cloudprovider.ReasonBareMetal),
				Entry("bare metal with a size suffix", ec2types.InstanceType("c7i.metal-24xl"), cloudprovider.ReasonBareMetal),
			)
			DescribeTable("should check the AMI supports the instance's settings",
				func(override ec2types.Instance, image ec2types.Image, reason string) {
					setInstance(override)
					images := awsEnv.EC2API.DescribeImagesOutput.Clone()
					for i := range images.Images {
						if lo.FromPtr(images.Images[i].ImageId) == amdAMIID {
							images.Images[i].EnaSupport = image.EnaSupport
							images.Images[i].SriovNetSupport = image.SriovNetSupport
							images.Images[i].TpmSupport = image.TpmSupport
							images.Images[i].BootMode = image.BootMode
						}
					}
					awsEnv.EC2API.DescribeImagesOutput.Set(images)
					expectUnsupportedReason(reason)
				},
				Entry("both support ENA", ec2types.Instance{EnaSupport: aws.Bool(true)}, ec2types.Image{EnaSupport: aws.Bool(true)}, ""),
				Entry("only the AMI supports ENA", ec2types.Instance{}, ec2types.Image{EnaSupport: aws.Bool(true)}, ""),
				Entry("only the instance has ENA enabled", ec2types.Instance{EnaSupport: aws.Bool(true)}, ec2types.Image{}, cloudprovider.ReasonEnaSupport),
				Entry("both support sriov-net", ec2types.Instance{SriovNetSupport: aws.String("simple")}, ec2types.Image{SriovNetSupport: aws.String("simple")}, ""),
				Entry("only the AMI supports sriov-net", ec2types.Instance{}, ec2types.Image{SriovNetSupport: aws.String("simple")}, ""),
				Entry("only the instance has sriov-net enabled", ec2types.Instance{SriovNetSupport: aws.String("simple")}, ec2types.Image{}, cloudprovider.ReasonSriovNetSupport),
				Entry("both support NitroTPM", ec2types.Instance{TpmSupport: aws.String("v2.0")}, ec2types.Image{TpmSupport: ec2types.TpmSupportValuesV20}, ""),
				Entry("only the AMI supports NitroTPM", ec2types.Instance{}, ec2types.Image{TpmSupport: ec2types.TpmSupportValuesV20}, ""),
				Entry("only the instance has NitroTPM enabled", ec2types.Instance{TpmSupport: aws.String("v2.0")}, ec2types.Image{}, cloudprovider.ReasonTpmSupport),
				Entry("both uefi", ec2types.Instance{CurrentInstanceBootMode: ec2types.InstanceBootModeValuesUefi}, ec2types.Image{BootMode: ec2types.BootModeValuesUefi}, ""),
				Entry("both legacy-bios", ec2types.Instance{CurrentInstanceBootMode: ec2types.InstanceBootModeValuesLegacyBios}, ec2types.Image{BootMode: ec2types.BootModeValuesLegacyBios}, ""),
				Entry("uefi-preferred AMI", ec2types.Instance{CurrentInstanceBootMode: ec2types.InstanceBootModeValuesLegacyBios}, ec2types.Image{BootMode: ec2types.BootModeValuesUefiPreferred}, ""),
				Entry("AMI without a boot mode", ec2types.Instance{CurrentInstanceBootMode: ec2types.InstanceBootModeValuesUefi}, ec2types.Image{}, ""),
				Entry("uefi AMI on a legacy-bios instance", ec2types.Instance{CurrentInstanceBootMode: ec2types.InstanceBootModeValuesLegacyBios}, ec2types.Image{BootMode: ec2types.BootModeValuesUefi}, cloudprovider.ReasonBootMode),
				Entry("legacy-bios AMI on a uefi instance", ec2types.Instance{CurrentInstanceBootMode: ec2types.InstanceBootModeValuesUefi}, ec2types.Image{BootMode: ec2types.BootModeValuesLegacyBios}, cloudprovider.ReasonBootMode),
			)
			DescribeTable("should report the drift operation in progress while the root volume replacement is unfinished",
				func(state ec2types.ReplaceRootVolumeTaskState) {
					storeTask(amdAMIID, state)
					_, err := provider.GetDriftStatus(ctx, nodeClaim)
					Expect(corecloudprovider.IsDriftOperationInProgressError(err)).To(BeTrue())
				},
				Entry("pending", ec2types.ReplaceRootVolumeTaskStatePending),
				Entry("in-progress", ec2types.ReplaceRootVolumeTaskStateInProgress),
				Entry("failing", ec2types.ReplaceRootVolumeTaskStateFailing),
			)
			DescribeTable("should report the drift operation in progress for any drift while the root volume replacement is unfinished",
				func(policy v1.AMIDriftPolicy, drift func()) {
					nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(policy)
					ExpectApplied(ctx, env.Client, nodeClass)
					storeTask(amdAMIID, ec2types.ReplaceRootVolumeTaskStateInProgress)
					drift()
					driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
					Expect(corecloudprovider.IsDriftOperationInProgressError(err)).To(BeTrue())
					Expect(driftStatus.Action).To(Equal(corecloudprovider.NoOp))
				},
				Entry("security group drift", v1.AMIDriftPolicyReplaceRootVolume, func() {
					setInstance(ec2types.Instance{SecurityGroups: []ec2types.GroupIdentifier{{GroupId: aws.String(fake.SecurityGroupID())}}})
				}),
				Entry("security group drift with amiDriftPolicy ReplaceInstance", v1.AMIDriftPolicyReplaceInstance, func() {
					setInstance(ec2types.Instance{SecurityGroups: []ec2types.GroupIdentifier{{GroupId: aws.String(fake.SecurityGroupID())}}})
				}),
				Entry("subnet drift", v1.AMIDriftPolicyReplaceRootVolume, func() {
					setInstance(ec2types.Instance{SubnetId: aws.String(fake.SubnetID())})
				}),
				Entry("static drift", v1.AMIDriftPolicyReplaceRootVolume, func() {
					nodeClaim.Annotations[v1.AnnotationEC2NodeClassHash] = "other-hash"
				}),
			)
			DescribeTable("should replace a NodeClaim whose root volume replacement failed",
				func(state ec2types.ReplaceRootVolumeTaskState) {
					storeTask(amdAMIID, state)
					expectUnsupportedReason(cloudprovider.ReasonRootVolumeReplacementFailed)
				},
				Entry("failed", ec2types.ReplaceRootVolumeTaskStateFailed),
				Entry("failed-detached", ec2types.ReplaceRootVolumeTaskStateFailedDetached),
			)
			It("should not drift a NodeClaim whose root volume was replaced with the EC2NodeClass AMI", func() {
				storeTask(amdAMIID, ec2types.ReplaceRootVolumeTaskStateSucceeded)
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus.Action).To(Equal(corecloudprovider.NoOp))
			})
			It("should reboot a NodeClaim whose root volume was replaced with an older AMI", func() {
				storeTask(fake.ImageID(), ec2types.ReplaceRootVolumeTaskStateSucceeded)
				driftStatus, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(err).ToNot(HaveOccurred())
				Expect(driftStatus).To(Equal(reboot))
			})
			It("should not call EC2 again for a cached unfinished task", func() {
				storeTask(amdAMIID, ec2types.ReplaceRootVolumeTaskStateInProgress)
				_, err := provider.GetDriftStatus(ctx, nodeClaim)
				Expect(corecloudprovider.IsDriftOperationInProgressError(err)).To(BeTrue())
				_, err = provider.GetDriftStatus(ctx, nodeClaim)
				Expect(corecloudprovider.IsDriftOperationInProgressError(err)).To(BeTrue())
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(1))
			})
		})
		Context("Reboot after AMI drift", func() {
			BeforeEach(func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{RebootForDrift: lo.ToPtr(true)}}))
				nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceRootVolume)
				nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
				nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: armAMIID}, {ID: amdAMIID}}
				setInPlaceUpgrade(&v1.InPlaceUpgrade{Supported: lo.ToPtr(true), LastTransitionTime: metav1.NewTime(fakeClock.Now())})
				setInstance(ec2types.Instance{InstanceType: "m5.large"})
				nodeClaim.Labels[corev1.LabelInstanceTypeStable] = "m5.large"
				ExpectApplied(ctx, env.Client, coretest.Node(coretest.NodeOptions{ProviderID: nodeClaim.Status.ProviderID}))
				nodeClaim.StatusConditions().SetTrueWithReason(karpv1.ConditionTypeDisruptionReason, string(karpv1.DisruptionReasonDrifted), string(karpv1.DisruptionReasonDrifted))
				nodeClaim.Status.ImageID = fake.ImageID()
			})
			It("should replace the root volume with the EC2NodeClass AMI for the instance type", func() {
				Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).To(Succeed())
				input := awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop()
				Expect(lo.FromPtr(input.InstanceId)).To(Equal(lo.FromPtr(instance.InstanceId)))
				Expect(lo.FromPtr(input.ImageId)).To(Equal(amdAMIID))
				Expect(awsEnv.EC2API.RebootInstancesBehavior.Calls()).To(Equal(0))
			})
			It("should tag the root volume replacement task like the instances Karpenter launches", func() {
				nodeClass.Spec.Tags = map[string]string{"team": "compute"}
				ExpectApplied(ctx, env.Client, nodeClass)
				Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).To(Succeed())
				input := awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop()
				Expect(input.TagSpecifications).To(HaveLen(1))
				Expect(input.TagSpecifications[0].ResourceType).To(Equal(ec2types.ResourceTypeReplaceRootVolumeTask))
				Expect(input.TagSpecifications[0].Tags).To(ConsistOf(
					ec2types.Tag{Key: aws.String("kubernetes.io/cluster/test-cluster"), Value: aws.String("owned")},
					ec2types.Tag{Key: aws.String(v1.EKSClusterNameTagKey), Value: aws.String("test-cluster")},
					ec2types.Tag{Key: aws.String(karpv1.NodePoolLabelKey), Value: aws.String(nodePool.Name)},
					ec2types.Tag{Key: aws.String(v1.LabelNodeClass), Value: aws.String(nodeClass.Name)},
					ec2types.Tag{Key: aws.String("team"), Value: aws.String("compute")},
				))
			})
			It("should reboot without replacing the root volume when the NodeClaim already runs the AMI", func() {
				nodeClaim.Status.ImageID = amdAMIID
				Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).To(Succeed())
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
				Expect(awsEnv.EC2API.RebootInstancesBehavior.Calls()).To(Equal(1))
			})
			It("should fail the reboot without replacing the root volume when the drift can no longer be resolved in place", func() {
				setInPlaceUpgrade(&v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable, LastTransitionTime: metav1.NewTime(fakeClock.Now())})
				Expect(corecloudprovider.IsNodeRebootFailedError(cloudProvider.Reboot(ctx, nodeClaim, "op-1"))).To(BeTrue())
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
				Expect(awsEnv.EC2API.RebootInstancesBehavior.Calls()).To(Equal(0))
			})
			It("should fail the reboot without replacing the root volume when no EC2NodeClass AMI is compatible with the instance type", func() {
				nodeClass.Status.AMIs = lo.Filter(nodeClass.Status.AMIs, func(ami v1.AMI, _ int) bool { return ami.ID == armAMIID })
				ExpectApplied(ctx, env.Client, nodeClass)
				Expect(corecloudprovider.IsNodeRebootFailedError(cloudProvider.Reboot(ctx, nodeClaim, "op-1"))).To(BeTrue())
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
				Expect(awsEnv.EC2API.RebootInstancesBehavior.Calls()).To(Equal(0))
			})
			It("should retry the reboot when the drift re-check fails", func() {
				setInPlaceUpgrade(nil)
				err := cloudProvider.Reboot(ctx, nodeClaim, "op-1")
				Expect(err).To(HaveOccurred())
				Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			})
			It("should wait for the running root volume replacement without starting another", func() {
				storeTask(fake.ImageID(), ec2types.ReplaceRootVolumeTaskStateInProgress)
				Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).To(Succeed())
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
				Expect(awsEnv.EC2API.RebootInstancesBehavior.Calls()).To(Equal(0))
			})
			It("should join the running root volume replacement when the reboot is retried", func() {
				Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).To(Succeed())
				nodeClaim.StatusConditions().SetTrueWithReason(karpv1.ConditionTypeRebooting, karpv1.RebootReasonRequested, "")
				Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).To(Succeed())
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))
			})
			It("should fail the reboot when the EC2NodeClass is gone", func() {
				ExpectDeleted(ctx, env.Client, nodeClass)
				Expect(corecloudprovider.IsNodeRebootFailedError(cloudProvider.Reboot(ctx, nodeClaim, "op-1"))).To(BeTrue())
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			})
			It("should fail the reboot when EC2 rejects the root volume replacement", func() {
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "InvalidParameterValue"})
				Expect(corecloudprovider.IsNodeRebootFailedError(cloudProvider.Reboot(ctx, nodeClaim, "op-1"))).To(BeTrue())
			})
			It("should reboot without replacing the root volume for a repair reboot", func() {
				nodeClaim.StatusConditions().SetTrueWithReason(karpv1.ConditionTypeDisruptionReason, string(karpv1.DisruptionReasonUnhealthy), string(karpv1.DisruptionReasonUnhealthy))
				Expect(cloudProvider.Reboot(ctx, nodeClaim, "op-1")).To(Succeed())
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
				Expect(awsEnv.EC2API.RebootInstancesBehavior.Calls()).To(Equal(1))
			})
		})
	})
	Context("Subnet Compatibility", func() {
		// Note when debugging these tests -
		// hard coded fixture data (ex. what the aws api will return) is maintained in fake/ec2api.go
		It("should default to the cluster's subnets", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			pod := coretest.UnschedulablePod(
				coretest.PodOptions{NodeSelector: map[string]string{corev1.LabelArchStable: karpv1.ArchitectureAmd64}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
			input := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(len(input.LaunchTemplateConfigs)).To(BeNumerically(">=", 1))

			foundNonGPULT := false
			for _, v := range input.LaunchTemplateConfigs {
				for _, ov := range v.Overrides {
					if ov.InstanceType == "m5.large" {
						foundNonGPULT = true
						Expect(v.Overrides).To(ContainElements(
							ec2types.FleetLaunchTemplateOverridesRequest{SubnetId: aws.String("subnet-test1"), ImageId: ov.ImageId, InstanceType: "m5.large", AvailabilityZone: aws.String("test-zone-1a"), Priority: lo.ToPtr(float64(0.096))},
							ec2types.FleetLaunchTemplateOverridesRequest{SubnetId: aws.String("subnet-test2"), ImageId: ov.ImageId, InstanceType: "m5.large", AvailabilityZone: aws.String("test-zone-1b"), Priority: lo.ToPtr(float64(0.096))},
							ec2types.FleetLaunchTemplateOverridesRequest{SubnetId: aws.String("subnet-test3"), ImageId: ov.ImageId, InstanceType: "m5.large", AvailabilityZone: aws.String("test-zone-1c"), Priority: lo.ToPtr(float64(0.096))},
						))
					}
				}
			}
			Expect(foundNonGPULT).To(BeTrue())
		})
		It("should launch instances into subnet with the most available IP addresses", func() {
			awsEnv.SubnetCache.Flush()
			awsEnv.EC2API.DescribeSubnetsBehavior.Output.Set(&ec2.DescribeSubnetsOutput{Subnets: []ec2types.Subnet{
				{SubnetId: aws.String("test-subnet-1"), AvailabilityZone: aws.String("test-zone-1a"), AvailabilityZoneId: aws.String("tstz1-1a"), AvailableIpAddressCount: aws.Int32(10),
					Tags: []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("test-subnet-1")}}},
				{SubnetId: aws.String("test-subnet-2"), AvailabilityZone: aws.String("test-zone-1a"), AvailabilityZoneId: aws.String("tstz1-1a"), AvailableIpAddressCount: aws.Int32(100),
					Tags: []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("test-subnet-2")}}},
			}})
			controller := nodeclass.NewController(awsEnv.Clock, env.Client, cloudProvider, recorder, fake.DefaultRegion, awsEnv.SubnetProvider, awsEnv.SecurityGroupProvider, awsEnv.AMIProvider, awsEnv.InstanceProfileProvider, awsEnv.InstanceTypesProvider, awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.ZonalShiftProvider, awsEnv.EC2API, awsEnv.ValidationCache, awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1a"}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(fake.SubnetsFromFleetRequest(createFleetInput)).To(ConsistOf("test-subnet-2"))
		})
		It("should launch instances into subnet with the most available IP addresses in-between cache refreshes", func() {
			awsEnv.SubnetCache.Flush()
			awsEnv.EC2API.DescribeSubnetsBehavior.Output.Set(&ec2.DescribeSubnetsOutput{Subnets: []ec2types.Subnet{
				{SubnetId: aws.String("test-subnet-1"), AvailabilityZone: aws.String("test-zone-1a"), AvailabilityZoneId: aws.String("tstz1-1a"), AvailableIpAddressCount: aws.Int32(10),
					Tags: []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("test-subnet-1")}}},
				{SubnetId: aws.String("test-subnet-2"), AvailabilityZone: aws.String("test-zone-1a"), AvailabilityZoneId: aws.String("tstz1-1a"), AvailableIpAddressCount: aws.Int32(11),
					Tags: []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("test-subnet-2")}}},
			}})
			controller := nodeclass.NewController(awsEnv.Clock, env.Client, cloudProvider, recorder, fake.DefaultRegion, awsEnv.SubnetProvider, awsEnv.SecurityGroupProvider, awsEnv.AMIProvider, awsEnv.InstanceProfileProvider, awsEnv.InstanceTypesProvider, awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.ZonalShiftProvider, awsEnv.EC2API, awsEnv.ValidationCache, awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(map[string]interface{}{
				"maxPods": int32(1),
			})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			pod1 := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1a"}})
			pod2 := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1a"}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod1, pod2)
			ExpectScheduled(ctx, env.Client, pod1)
			ExpectScheduled(ctx, env.Client, pod2)
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(fake.SubnetsFromFleetRequest(createFleetInput)).To(ConsistOf("test-subnet-2"))
			// Provision for another pod that should now use the other subnet since we've consumed some from the first launch.
			pod3 := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1a"}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod3)
			ExpectScheduled(ctx, env.Client, pod3)
			createFleetInput = awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(fake.SubnetsFromFleetRequest(createFleetInput)).To(ConsistOf("test-subnet-1"))
		})
		It("should update in-flight IPs when a CreateFleet error occurs", func() {
			awsEnv.EC2API.DescribeSubnetsBehavior.Output.Set(&ec2.DescribeSubnetsOutput{Subnets: []ec2types.Subnet{
				{SubnetId: aws.String("test-subnet-1"), AvailabilityZone: aws.String("test-zone-1a"), AvailableIpAddressCount: aws.Int32(10),
					Tags: []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("test-subnet-1")}}},
			}})
			pod1 := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1a"}})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, pod1)
			awsEnv.EC2API.CreateFleetBehavior.Error.Set(fmt.Errorf("CreateFleet synthetic error"))
			bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod1)
			Expect(len(bindings.Bindings)).To(Equal(0))
		})
		It("should launch instances into subnets that are excluded by another NodePool", func() {
			awsEnv.EC2API.Subnets.Store("test-zone-1a", ec2types.Subnet{
				SubnetId:                aws.String("test-subnet-1"),
				AvailabilityZone:        aws.String("test-zone-1a"),
				AvailabilityZoneId:      aws.String("tstz1-1a"),
				AvailableIpAddressCount: aws.Int32(10),
				Tags:                    []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("test-subnet-1")}},
			})
			awsEnv.EC2API.Subnets.Store("test-zone-1b", ec2types.Subnet{
				SubnetId:                aws.String("test-subnet-2"),
				AvailabilityZone:        aws.String("test-zone-1b"),
				AvailabilityZoneId:      aws.String("tstz1-1a"),
				AvailableIpAddressCount: aws.Int32(100),
				Tags:                    []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("test-subnet-2")}},
			})
			nodeClass.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{{Tags: map[string]string{"Name": "test-subnet-1"}}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			controller := nodeclass.NewController(awsEnv.Clock, env.Client, cloudProvider, recorder, fake.DefaultRegion, awsEnv.SubnetProvider, awsEnv.SecurityGroupProvider, awsEnv.AMIProvider, awsEnv.InstanceProfileProvider, awsEnv.InstanceTypesProvider, awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.ZonalShiftProvider, awsEnv.EC2API, awsEnv.ValidationCache, awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			podSubnet1 := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, podSubnet1)
			ExpectScheduled(ctx, env.Client, podSubnet1)
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(fake.SubnetsFromFleetRequest(createFleetInput)).To(ConsistOf("test-subnet-1"))

			nodeClass2 := test.EC2NodeClass(v1.EC2NodeClass{
				Spec: v1.EC2NodeClassSpec{
					SubnetSelectorTerms: []v1.SubnetSelectorTerm{
						{
							Tags: map[string]string{"Name": "test-subnet-2"},
						},
					},
					SecurityGroupSelectorTerms: []v1.SecurityGroupSelectorTerm{
						{
							Tags: map[string]string{"*": "*"},
						},
					},
				},
				Status: v1.EC2NodeClassStatus{
					AMIs: nodeClass.Status.AMIs,
					SecurityGroups: []v1.SecurityGroup{
						{
							ID: "sg-test1",
						},
					},
				},
			})
			nodePool2 := coretest.NodePool(karpv1.NodePool{
				Spec: karpv1.NodePoolSpec{
					Template: karpv1.NodeClaimTemplate{
						Spec: karpv1.NodeClaimTemplateSpec{
							NodeClassRef: &karpv1.NodeClassReference{
								Group: object.GVK(nodeClass2).Group,
								Kind:  object.GVK(nodeClass2).Kind,
								Name:  nodeClass2.Name,
							},
						},
					},
				},
			})
			ExpectApplied(ctx, env.Client, nodePool2, nodeClass2)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass2)
			podSubnet2 := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool2.Name}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, podSubnet2)
			ExpectScheduled(ctx, env.Client, podSubnet2)
			createFleetInput = awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			Expect(fake.SubnetsFromFleetRequest(createFleetInput)).To(ConsistOf("test-subnet-2"))
		})
		It("should launch instances with an alternate NodePool when a NodeClass selects 0 subnets, security groups, or amis", func() {
			misconfiguredNodeClass := test.EC2NodeClass(v1.EC2NodeClass{
				Spec: v1.EC2NodeClassSpec{
					// select nothing!
					SubnetSelectorTerms: []v1.SubnetSelectorTerm{
						{
							Tags: map[string]string{"Name": "nothing"},
						},
					},
					// select nothing!
					SecurityGroupSelectorTerms: []v1.SecurityGroupSelectorTerm{
						{
							Tags: map[string]string{"Name": "nothing"},
						},
					},
					AMIFamily: lo.ToPtr(v1.AMIFamilyCustom),
					// select nothing!
					AMISelectorTerms: []v1.AMISelectorTerm{
						{
							Tags: map[string]string{"Name": "nothing"},
						},
					},
				},
			})
			nodePool2 := coretest.NodePool(karpv1.NodePool{
				Spec: karpv1.NodePoolSpec{
					Template: karpv1.NodeClaimTemplate{
						Spec: karpv1.NodeClaimTemplateSpec{
							NodeClassRef: &karpv1.NodeClassReference{
								Group: object.GVK(misconfiguredNodeClass).Group,
								Kind:  object.GVK(misconfiguredNodeClass).Kind,
								Name:  misconfiguredNodeClass.Name,
							},
						},
					},
				},
			})
			ExpectApplied(ctx, env.Client, nodePool, nodePool2, nodeClass, misconfiguredNodeClass)
			pod := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
		})
	})
	Context("EFA", func() {
		It("should include vpc.amazonaws.com/efa on a nodeclaim if it requests it", func() {
			nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"p5.48xlarge"},
				},
			}
			nodeClaim.Spec.Resources.Requests = corev1.ResourceList{v1.ResourceEFA: resource.MustParse("1")}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
			cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
			Expect(err).To(BeNil())
			Expect(lo.Keys(cloudProviderNodeClaim.Status.Allocatable)).To(ContainElement(v1.ResourceEFA))
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			ltInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
			ExpectLaunchTemplateNetworkInterfaces(ltInput, true, []*v1.NetworkInterface{})
		})
		It("should attach EFA interfaces when the nodeclaim was allocated dra.net devices", func() {
			// A DRA claim for EFA reaches the NodeClaim only through the driver list core records on it, never as
			// the extended resource. Without the interfaces dranet publishes no EFA devices on the launched node.
			nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"p5.48xlarge"},
				},
			}
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{
				karpv1.DRADriversAnnotationKey: strings.Join([]string{nvidiadra.DriverName, efadra.DriverName}, ","),
			})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
			cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
			Expect(err).To(BeNil())
			// The interfaces are attached either way, so the extended resource is advertised the same as for a request.
			Expect(lo.Keys(cloudProviderNodeClaim.Status.Allocatable)).To(ContainElement(v1.ResourceEFA))
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			ltInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
			// The all-EFA check below passes on an empty list, so pin that interfaces were attached at all.
			Expect(ltInput.LaunchTemplateData.NetworkInterfaces).ToNot(BeEmpty())
			ExpectLaunchTemplateNetworkInterfaces(ltInput, true, []*v1.NetworkInterface{})
		})
		It("shouldn't attach EFA interfaces when the nodeclaim was only allocated devices from other DRA drivers", func() {
			nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"p5.48xlarge"},
				},
			}
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{
				karpv1.DRADriversAnnotationKey: nvidiadra.DriverName,
			})
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
			cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
			Expect(err).To(BeNil())
			Expect(lo.Keys(cloudProviderNodeClaim.Status.Allocatable)).ToNot(ContainElement(v1.ResourceEFA))
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			ltInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
			for _, ni := range ltInput.LaunchTemplateData.NetworkInterfaces {
				Expect(lo.FromPtr(ni.InterfaceType)).ToNot(Equal(string(ec2types.NetworkInterfaceTypeEfa)))
			}
		})
		It("shouldn't include vpc.amazonaws.com/efa on a nodeclaim if it doesn't request it", func() {
			nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"p5.48xlarge"},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
			cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
			Expect(err).To(BeNil())
			Expect(lo.Keys(cloudProviderNodeClaim.Status.Allocatable)).ToNot(ContainElement(v1.ResourceEFA))
		})
		It("should include vpc.amazonaws.com/efa on a nodeclaim if nodeclass configured with EFA-only interfaces", func() {
			nodeClass.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: 0,
					DeviceIndex:      1,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
			}
			nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"p5.48xlarge"},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
			cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
			Expect(err).To(BeNil())
			Expect(lo.Keys(cloudProviderNodeClaim.Status.Allocatable)).To(ContainElement(v1.ResourceEFA))
			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			ltInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
			ExpectLaunchTemplateNetworkInterfaces(ltInput, false, nodeClass.Spec.NetworkInterfaces)
		})
		It("should not include vpc.amazonaws.com/efa on a nodeclaim if nodeclass configured with only interface (ENA) network interfaces", func() {
			nodeClass.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: 1,
					DeviceIndex:      1,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
			}
			nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"p5.48xlarge"},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, nodeClaim)
			cloudProviderNodeClaim, err := cloudProvider.Create(ctx, nodeClaim)
			Expect(err).To(BeNil())
			Expect(lo.Keys(cloudProviderNodeClaim.Status.Allocatable)).ToNot(ContainElement(v1.ResourceEFA))

			Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Len()).To(BeNumerically(">=", 1))
			ltInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
			ExpectLaunchTemplateNetworkInterfaces(ltInput, false, nodeClass.Spec.NetworkInterfaces)
		})
	})
	Context("Scheduling Properties", func() {
		var cfg schedulingproperties.Config
		BeforeEach(func() {
			// Let generated pods select any capacity type the instance types offer.
			nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{}
			ExpectApplied(ctx, env.Client, nodePool, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())
			cfg = schedulingproperties.Config{
				CloudProvider: cloudProvider,
				InstanceTypes: instanceTypes,
				NodePool:      nodePool,
				// Mirrors the launch controller, which merges the NodeClaim's labels over the ones Create resolves.
				Launch: func(ctx context.Context, nodeClaim *karpv1.NodeClaim) (*karpv1.NodeClaim, error) {
					created, err := cloudProvider.Create(ctx, nodeClaim)
					if err != nil {
						return nil, err
					}
					return lifecycle.PopulateNodeClaimDetails(nodeClaim.DeepCopy(), created), nil
				},
				// Karpenter rejects pods selecting the NodeClass label because its domain is restricted, even though it
				// stamps that label on every node. See kubernetes-sigs/karpenter#3422.
				KnownDeviations: sets.New(v1.LabelNodeClass),
				Checks:          20,
			}
		})
		It("should place pods that a launchable node satisfies", func() {
			schedulingproperties.ExpectSatisfiablePodsArePlaced(ctx, GinkgoT(), cfg)
		})
		It("should only place pods on nodes that fit them", func() {
			schedulingproperties.ExpectPlacementsFitNodes(ctx, GinkgoT(), cfg)
		})
		It("should schedule equivalent pods alike", func() {
			schedulingproperties.ExpectEquivalentPodsScheduleAlike(ctx, GinkgoT(), cfg)
		})
	})
	Context("Capacity Reservations", func() {
		const reservationCapacity = 10
		var crs []ec2types.CapacityReservation
		BeforeEach(func() {
			crs = []ec2types.CapacityReservation{}
			crs = lo.FlatMap(v1.CapacityReservationType("").Values(), func(crt v1.CapacityReservationType, _ int) []ec2types.CapacityReservation {
				return lo.FilterMap([]bool{true, false}, func(interruptible bool, _ int) (ec2types.CapacityReservation, bool) {
					if interruptible && crt == v1.CapacityReservationTypeCapacityBlock {
						return ec2types.CapacityReservation{}, false
					}
					return ec2types.CapacityReservation{
						AvailabilityZone:       lo.ToPtr("test-zone-1a"),
						InstanceType:           lo.ToPtr("m5.large"),
						OwnerId:                lo.ToPtr("012345678901"),
						InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
						CapacityReservationId:  lo.ToPtr(fmt.Sprintf("cr-m5.large-1a-%s-%s", string(crt), strconv.FormatBool(interruptible))),
						AvailableInstanceCount: lo.ToPtr[int32](reservationCapacity),
						State:                  ec2types.CapacityReservationStateActive,
						ReservationType:        ec2types.CapacityReservationType(crt),
						Interruptible:          lo.ToPtr(interruptible),
					}, true
				})
			})
			for _, cr := range crs {
				awsEnv.CapacityReservationProvider.SetAvailableInstanceCount(*cr.CapacityReservationId, 10)
			}
			awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{
				CapacityReservations: crs,
			})
			nodeClass.Status.CapacityReservations = lo.Map(crs, func(cr ec2types.CapacityReservation, _ int) v1.CapacityReservation {
				return lo.Must(v1.CapacityReservationFromEC2(awsEnv.Clock, &cr))
			})
			nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{karpv1.CapacityTypeReserved},
			}}
		})
		It("should mark capacity reservations as launched", func() {
			pod := coretest.UnschedulablePod()
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			ncs := ExpectNodeClaims(ctx, env.Client)
			Expect(ncs).To(HaveLen(1))
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount(ncs[0].Labels[corecloudprovider.ReservationIDLabel])).To(Equal(9))
		})
		It("should mark capacity reservations as terminated", func() {
			pod := coretest.UnschedulablePod()
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			ncs := ExpectNodeClaims(ctx, env.Client)
			Expect(ncs).To(HaveLen(1))

			// Attempt the first delete - since the instance still exists we shouldn't increment the availability count
			err := cloudProvider.Delete(ctx, ncs[0])
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeFalse())
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount(ncs[0].Labels[corecloudprovider.ReservationIDLabel])).To(Equal(9))

			// Attempt again after clearing the instance from the EC2 output. Now that we get a NotFound error, expect
			// availability to be incremented.
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{})
			err = cloudProvider.Delete(ctx, ncs[0])
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount(ncs[0].Labels[corecloudprovider.ReservationIDLabel])).To(Equal(10))
		})
		It("should not double-count a terminated instance when Delete is called again after NotFound", func() {
			pod := coretest.UnschedulablePod()
			ExpectApplied(ctx, env.Client, nodePool, nodeClass, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
			ncs := ExpectNodeClaims(ctx, env.Client)
			Expect(ncs).To(HaveLen(1))
			id := ncs[0].Labels[corecloudprovider.ReservationIDLabel]
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount(id)).To(Equal(9))
			awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{})
			// Core calls Delete from node termination (until NotFound) and again from the NodeClaim lifecycle finalizer.
			Expect(corecloudprovider.IsNodeClaimNotFoundError(cloudProvider.Delete(ctx, ncs[0]))).To(BeTrue())
			Expect(corecloudprovider.IsNodeClaimNotFoundError(cloudProvider.Delete(ctx, ncs[0]))).To(BeTrue())
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount(id)).To(Equal(10))
		})
		DescribeTable(
			"should include capacity reservation labels",
			func(crt v1.CapacityReservationType, interruptible bool) {
				pod := coretest.UnschedulablePod(coretest.PodOptions{
					NodeSelector: map[string]string{
						v1.LabelCapacityReservationType:          string(crt),
						v1.LabelCapacityReservationInterruptible: strconv.FormatBool(interruptible),
					},
				})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass, pod)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
				ncs := ExpectNodeClaims(ctx, env.Client)
				Expect(ncs).To(HaveLen(1))
				Expect(ncs[0].Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
				expectedCR := lo.Must(lo.Find(crs, func(cr ec2types.CapacityReservation) bool {
					return string(cr.ReservationType) == string(crt) && *cr.Interruptible == interruptible
				}))
				Expect(ncs[0].Labels).To(HaveKeyWithValue(corecloudprovider.ReservationIDLabel, *expectedCR.CapacityReservationId))
				Expect(ncs[0].Labels).To(HaveKeyWithValue(v1.LabelCapacityReservationType, string(crt)))
				Expect(ncs[0].Labels).To(HaveKeyWithValue(v1.LabelCapacityReservationInterruptible, strconv.FormatBool(interruptible)))

			},
			Entry("when the capacity reservation type is default non-interruptible", v1.CapacityReservationTypeDefault, false),
			Entry("when the capacity reservation type is default interruptible", v1.CapacityReservationTypeDefault, true),
			Entry("when the capacity reservation type is capacity-block", v1.CapacityReservationTypeCapacityBlock, false),
		)
	})
})

func ExpectLaunchTemplateNetworkInterfaces(ltInput *ec2.CreateLaunchTemplateInput, allEFA bool, expectedNetworkInterfaces []*v1.NetworkInterface) {
	GinkgoHelper()

	actualNetworkInterfaces := ltInput.LaunchTemplateData.NetworkInterfaces

	if allEFA {
		for _, actualNetworkInterface := range actualNetworkInterfaces {
			Expect(actualNetworkInterface.InterfaceType).To(Not(BeNil()))
			Expect(lo.FromPtr(actualNetworkInterface.InterfaceType)).To(Equal(string(ec2types.NetworkInterfaceTypeEfa)))
		}
		return
	}

	Expect(actualNetworkInterfaces).To(HaveLen(len(expectedNetworkInterfaces)))

	for _, expected := range expectedNetworkInterfaces {
		actualNetworkInterface, found := lo.Find(actualNetworkInterfaces, func(i ec2types.LaunchTemplateInstanceNetworkInterfaceSpecificationRequest) bool {
			return lo.FromPtr(i.NetworkCardIndex) == lo.FromPtr(expected).NetworkCardIndex && lo.FromPtr(i.DeviceIndex) == lo.FromPtr(expected).DeviceIndex
		})
		Expect(found).To(BeTrue(), fmt.Sprintf("network interface with NetworkCardIndex=%d DeviceIndex=%d not found",
			lo.FromPtr(expected).NetworkCardIndex, lo.FromPtr(expected).DeviceIndex))
		Expect(actualNetworkInterface.InterfaceType).To(Not(BeNil()))
		Expect(lo.FromPtr(actualNetworkInterface.InterfaceType)).To(Equal(string(lo.FromPtr(expected).InterfaceType)))
	}
}
