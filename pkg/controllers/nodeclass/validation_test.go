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

package nodeclass_test

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/awslabs/operatorpkg/object"
	"github.com/awslabs/operatorpkg/status"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/version"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/nodeclass"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("NodeClass Validation Status Controller", func() {
	Context("Preconditions", func() {
		var reconciler *nodeclass.Validation
		BeforeEach(func() {
			reconciler = nodeclass.NewValidationReconciler(env.Clock, env.Client, cloudProvider, awsEnv.EC2API, awsEnv.AMIResolver, awsEnv.InstanceTypesProvider, awsEnv.LaunchTemplateProvider, awsEnv.ValidationCache, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
			for _, cond := range []string{
				v1.ConditionTypeAMIsReady,
				v1.ConditionTypeInstanceProfileReady,
				v1.ConditionTypeSecurityGroupsReady,
				v1.ConditionTypeSubnetsReady,
			} {
				nodeClass.StatusConditions().SetTrue(cond)
			}
		})
		DescribeTable(
			"should set validated status condition to false when any required condition is false",
			func(cond string) {
				nodeClass.StatusConditions().SetFalse(cond, "test", "test")
				_, err := reconciler.Reconcile(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonDependenciesNotReady))
			},
			Entry(v1.ConditionTypeAMIsReady, v1.ConditionTypeAMIsReady),
			Entry(v1.ConditionTypeInstanceProfileReady, v1.ConditionTypeInstanceProfileReady),
			Entry(v1.ConditionTypeSecurityGroupsReady, v1.ConditionTypeSecurityGroupsReady),
			Entry(v1.ConditionTypeSubnetsReady, v1.ConditionTypeSubnetsReady),
		)
		DescribeTable(
			"should set validated status condition to unknown when no required condition is false and any are unknown",
			func(cond string) {
				nodeClass.StatusConditions().SetUnknown(cond)
				_, err := reconciler.Reconcile(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsUnknown()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonDependenciesNotReady))
			},
			Entry(v1.ConditionTypeAMIsReady, v1.ConditionTypeAMIsReady),
			Entry(v1.ConditionTypeInstanceProfileReady, v1.ConditionTypeInstanceProfileReady),
			Entry(v1.ConditionTypeSecurityGroupsReady, v1.ConditionTypeSecurityGroupsReady),
			Entry(v1.ConditionTypeSubnetsReady, v1.ConditionTypeSubnetsReady),
		)
	})
	Context("CIDR Resolution Precondition", func() {
		BeforeEach(func() {
			nodeClass = test.EC2NodeClass(v1.EC2NodeClass{
				Spec: v1.EC2NodeClassSpec{
					SubnetSelectorTerms: []v1.SubnetSelectorTerm{
						{
							Tags: map[string]string{"*": "*"},
						},
					},
					SecurityGroupSelectorTerms: []v1.SecurityGroupSelectorTerm{
						{
							Tags: map[string]string{"*": "*"},
						},
					},
					AMIFamily: lo.ToPtr(v1.AMIFamilyCustom),
					AMISelectorTerms: []v1.AMISelectorTerm{
						{
							Tags: map[string]string{"*": "*"},
						},
					},
				},
			})
			// Cluster CIDR will only be resolved once per lifetime of the launch template provider, reset to nil between tests
			awsEnv.LaunchTemplateProvider.ClusterCIDR.Store(nil)
		})
		DescribeTable(
			"shouldn't resolve cluster CIDR for non-AL2023 NodeClasses",
			func(family string, terms []v1.AMISelectorTerm) {
				if version.MustParseGeneric(awsEnv.VersionProvider.Get(ctx)).Minor() > 32 {
					Skip("AL2 is not supported on versions > 1.32")
				}

				// Skip Windows 2025 on versions < 1.35
				if family == v1.AMIFamilyWindows2025 && version.MustParseGeneric(awsEnv.VersionProvider.Get(ctx)).Minor() < 35 {
					Skip("Windows 2025 requires EKS version 1.35+, current version: " + awsEnv.VersionProvider.Get(ctx))
				}

				nodeClass.Spec.AMIFamily = lo.ToPtr(family)
				nodeClass.Spec.AMISelectorTerms = terms
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				Expect(awsEnv.LaunchTemplateProvider.ClusterCIDR.Load()).To(BeNil())
			},
			Entry(v1.AMIFamilyAL2, v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}),
			Entry(v1.AMIFamilyBottlerocket, v1.AMIFamilyBottlerocket, []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}),
			Entry(v1.AMIFamilyWindows2019, v1.AMIFamilyWindows2019, []v1.AMISelectorTerm{{Alias: "windows2019@latest"}}),
			Entry(v1.AMIFamilyWindows2022, v1.AMIFamilyWindows2022, []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}),
			Entry(v1.AMIFamilyWindows2025, v1.AMIFamilyWindows2025, []v1.AMISelectorTerm{{Alias: "windows2025@latest"}}),
			Entry(v1.AMIFamilyCustom, v1.AMIFamilyCustom, []v1.AMISelectorTerm{{ID: "ami-12345"}}),
		)
		It("should resolve cluster CIDR for IPv4 clusters", func() {
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2023@latest"}}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			Expect(lo.FromPtr(awsEnv.LaunchTemplateProvider.ClusterCIDR.Load())).To(Equal("10.100.0.0/16"))
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().IsTrue(v1.ConditionTypeValidationSucceeded)).To(BeTrue())
		})
		It("should resolve cluster CIDR for IPv6 clusters", func() {
			awsEnv.EKSAPI.DescribeClusterBehavior.Output.Set(&eks.DescribeClusterOutput{
				Cluster: &ekstypes.Cluster{
					KubernetesNetworkConfig: &ekstypes.KubernetesNetworkConfigResponse{
						ServiceIpv6Cidr: lo.ToPtr("2001:db8::/64"),
					},
					Version: lo.ToPtr("1.32"),
				},
			})
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2023@latest"}}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			Expect(lo.FromPtr(awsEnv.LaunchTemplateProvider.ClusterCIDR.Load())).To(Equal("2001:db8::/64"))
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().IsTrue(v1.ConditionTypeValidationSucceeded)).To(BeTrue())
		})
	})
	Context("Tag Validation", func() {
		BeforeEach(func() {
			nodeClass = test.EC2NodeClass(v1.EC2NodeClass{
				Spec: v1.EC2NodeClassSpec{
					SubnetSelectorTerms: []v1.SubnetSelectorTerm{
						{
							Tags: map[string]string{"*": "*"},
						},
					},
					SecurityGroupSelectorTerms: []v1.SecurityGroupSelectorTerm{
						{
							Tags: map[string]string{"*": "*"},
						},
					},
					AMIFamily: lo.ToPtr(v1.AMIFamilyCustom),
					AMISelectorTerms: []v1.AMISelectorTerm{
						{
							Tags: map[string]string{"*": "*"},
						},
					},
					Tags: map[string]string{
						"kubernetes.io/cluster/anothercluster": "owned",
					},
				},
			})
		})
		DescribeTable("should update status condition on nodeClass as NotReady when tag validation fails", func(illegalTag map[string]string) {
			nodeClass.Spec.Tags = illegalTag
			ExpectApplied(ctx, env.Client, nodeClass)
			err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
			Expect(err).To(HaveOccurred())
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal("TagValidationFailed"))
			Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(status.ConditionReady).Message).To(Equal("ValidationSucceeded=False"))
		},
			Entry("kubernetes.io/cluster*", map[string]string{"kubernetes.io/cluster/acluster": "owned"}),
			Entry(v1.NodePoolTagKey, map[string]string{v1.NodePoolTagKey: "testnodepool"}),
			Entry(v1.EKSClusterNameTagKey, map[string]string{v1.EKSClusterNameTagKey: "acluster"}),
			Entry(v1.NodeClassTagKey, map[string]string{v1.NodeClassTagKey: "testnodeclass"}),
			Entry(v1.NodeClaimTagKey, map[string]string{v1.NodeClaimTagKey: "testnodeclaim"}),
		)
		It("should update status condition as Ready when tags are valid", func() {
			nodeClass.Spec.Tags = map[string]string{}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)

			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsTrue()).To(BeTrue())
		})
	})
	Context("NVIDIA Consumable Capacity Validation", func() {
		BeforeEach(func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{DRANVIDIAGPU: lo.ToPtr(true)}}))
		})
		DescribeTable("should set DRADisabled when the annotation enables sharing but the DRANVIDIAGPU gate is off",
			func(value string) {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{DRANVIDIAGPU: lo.ToPtr(false)}}))
				nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
					v1.AnnotationNVIDIAConsumableCapacity: value,
				})
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonDRADisabled))
			},
			Entry("memory", "memory"),
			Entry("unlimited", "unlimited"),
			Entry("a share count", "4"),
		)
		DescribeTable("should not set DRADisabled when the annotation enables no sharing and the DRANVIDIAGPU gate is off",
			func(value string) {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{DRANVIDIAGPU: lo.ToPtr(false)}}))
				nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
					v1.AnnotationNVIDIAConsumableCapacity: value,
				})
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).ToNot(Equal(nodeclass.ConditionReasonDRADisabled))
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).ToNot(Equal(nodeclass.ConditionReasonConsumableCapacityInvalid))
			},
			Entry("disabled", "disabled"),
			Entry("empty", ""),
		)
		It("should report an invalid annotation as invalid even when the DRANVIDIAGPU gate is off", func() {
			// The value is wrong regardless of the gate, and that is the more actionable of the two errors.
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{DRANVIDIAGPU: lo.ToPtr(false)}}))
			nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
				v1.AnnotationNVIDIAConsumableCapacity: "sometimes",
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonConsumableCapacityInvalid))
		})
		// The annotation is free-form, so the reconciler is the only thing that checks it. A bad value blocks
		// launch rather than being guessed at, since Karpenter can't read the driver's actual configuration.
		DescribeTable("should set InvalidNVIDIAConsumableCapacity when the annotation is not a mode the driver accepts",
			func(value string) {
				nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
					v1.AnnotationNVIDIAConsumableCapacity: value,
				})
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonConsumableCapacityInvalid))
			},
			Entry("zero shares", "0"),
			Entry("negative shares", "-1"),
			Entry("a quantity", "1Gi"),
			Entry("an unknown mode", "shares"),
		)
		DescribeTable("should not reject a mode the driver accepts",
			func(value string) {
				nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
					v1.AnnotationNVIDIAConsumableCapacity: value,
				})
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).ToNot(Equal(nodeclass.ConditionReasonConsumableCapacityInvalid))
			},
			Entry("disabled", "disabled"),
			Entry("memory", "memory"),
			Entry("unlimited", "unlimited"),
			Entry("a share count", "4"),
		)
	})
	Context("Kubelet Configuration Validation", func() {
		// spec.kubelet is an open map the API server can't validate, so ValidateKubeletConfig performs the
		// structural checks at reconcile time. This runs before the expression gate and required-condition
		// checks, so it needs no additional setup, and it surfaces InvalidKubeletConfiguration on a rejection
		// rather than returning a reconcile error (the config can't be fixed by a requeue).
		DescribeTable("should set InvalidKubeletConfiguration when the kubelet config is structurally invalid",
			func(kc v1.KubeletConfiguration) {
				nodeClass.Spec.Kubelet = kc
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonInvalidKubeletConfiguration))
			},
			Entry("imageGCHighThresholdPercent less than imageGCLowThresholdPercent", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				ImageGCHighThresholdPercent: lo.ToPtr[int32](10),
				ImageGCLowThresholdPercent:  lo.ToPtr[int32](60),
			})),
			Entry("imageGCHighThresholdPercent below 0", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				ImageGCHighThresholdPercent: lo.ToPtr[int32](-10),
			})),
			Entry("imageGCLowThresholdPercent below 0", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				ImageGCLowThresholdPercent: lo.ToPtr[int32](-10),
			})),
			Entry("evictionHard percentage that isn't a number", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				EvictionHard: map[string]string{"memory.available": "NaN%"},
			})),
		)
	})
	Context("Block Device Mapping Validation", func() {
		ebs := &v1.BlockDevice{VolumeSize: lo.ToPtr("20Gi")}
		DescribeTable("should set InvalidBlockDeviceMappings when an entry can't be launched with",
			func(message string, bdms ...*v1.BlockDeviceMapping) {
				nodeClass.Spec.BlockDeviceMappings = bdms
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				condition := nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded)
				Expect(condition.IsFalse()).To(BeTrue())
				Expect(condition.Reason).To(Equal(nodeclass.ConditionReasonInvalidBlockDeviceMappings))
				Expect(condition.Message).To(Equal(message))
				Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
			},
			Entry("root volume without ebs", "spec.blockDeviceMappings[0].ebs: must be set",
				&v1.BlockDeviceMapping{DeviceName: lo.ToPtr("/dev/xvda"), RootVolume: true}),
			Entry("ebs without deviceName", "spec.blockDeviceMappings[0].deviceName: must be set",
				&v1.BlockDeviceMapping{EBS: ebs}),
			Entry("ebs with an empty deviceName", "spec.blockDeviceMappings[0].deviceName: must be set",
				&v1.BlockDeviceMapping{DeviceName: lo.ToPtr(""), EBS: ebs}),
			Entry("invalid entry after a valid one", "spec.blockDeviceMappings[1].deviceName: must be set; spec.blockDeviceMappings[1].ebs: must be set",
				&v1.BlockDeviceMapping{DeviceName: lo.ToPtr("/dev/xvda"), EBS: ebs}, &v1.BlockDeviceMapping{}),
		)
		DescribeTable("should mark a ready NodeClass that hasn't been edited NotReady when an entry doesn't set ebs",
			func(disableDryRun bool) {
				controller = nodeclass.NewController(
					awsEnv.Clock,
					env.Client,
					cloudProvider,
					events.NewRecorder(&record.FakeRecorder{}),
					fake.DefaultRegion,
					awsEnv.SubnetProvider,
					awsEnv.SecurityGroupProvider,
					awsEnv.AMIProvider,
					awsEnv.InstanceProfileProvider,
					awsEnv.InstanceTypesProvider,
					awsEnv.LaunchTemplateProvider,
					awsEnv.CapacityReservationProvider,
					awsEnv.PlacementGroupProvider,
					awsEnv.RootVolumeProvider,
					awsEnv.EC2API,
					awsEnv.ValidationCache,
					awsEnv.RecreationCache,
					awsEnv.AMIResolver,
					awsEnv.CELEnvironment,
					disableDryRun,
				)
				nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{DeviceName: lo.ToPtr("/dev/xvdb")}}
				ExpectApplied(ctx, env.Client, nodeClass)
				for _, condition := range []string{
					v1.ConditionTypeAMIsReady,
					v1.ConditionTypeSubnetsReady,
					v1.ConditionTypeSecurityGroupsReady,
					v1.ConditionTypeInstanceProfileReady,
					v1.ConditionTypeCapacityReservationsReady,
					v1.ConditionTypePlacementGroupReady,
					v1.ConditionTypeValidationSucceeded,
				} {
					nodeClass.StatusConditions().SetTrue(condition)
				}
				ExpectApplied(ctx, env.Client, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				ready := nodeClass.StatusConditions().Get(status.ConditionReady)
				Expect(ready.IsTrue()).To(BeTrue())
				Expect(ready.ObservedGeneration).To(Equal(nodeClass.Generation))

				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonInvalidBlockDeviceMappings))
				Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
			},
			Entry("with dry run enabled", false),
			Entry("with dry run disabled", true),
		)
		DescribeTable("should accept entries that set deviceName and ebs",
			func(family string, bdms ...*v1.BlockDeviceMapping) {
				nodeClass.Spec.AMIFamily = lo.ToPtr(family)
				nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Tags: map[string]string{"*": "*"}}}
				nodeClass.Spec.BlockDeviceMappings = bdms
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().IsTrue(v1.ConditionTypeValidationSucceeded)).To(BeTrue())
			},
			Entry("none", v1.AMIFamilyAL2023),
			Entry("root volume with only a snapshot", v1.AMIFamilyAL2023,
				&v1.BlockDeviceMapping{DeviceName: lo.ToPtr("/dev/xvda"), RootVolume: true, EBS: &v1.BlockDevice{SnapshotID: lo.ToPtr("snap-xxxxxxxx")}}),
			Entry("several volumes on a custom AMI", v1.AMIFamilyCustom,
				&v1.BlockDeviceMapping{DeviceName: lo.ToPtr("/dev/xvda"), EBS: ebs}, &v1.BlockDeviceMapping{DeviceName: lo.ToPtr("/dev/xvdb"), EBS: ebs}),
		)
	})
	Context("Kubelet Field AMI Family Support", func() {
		// Only AL2023 renders the raw kubelet config through to the node, so other families apply just
		// the subset Karpenter maps to bootstrap and would silently drop the rest. These specs assert
		// such fields are rejected with UnsupportedKubeletConfiguration rather than dropped, that AL2023
		// still accepts them, and that Custom (which owns its own userdata) is exempt.
		DescribeTable("should reject a kubelet field the AMI family won't apply",
			func(family string, terms []v1.AMISelectorTerm, kc v1.KubeletConfiguration) {
				nodeClass.Spec.AMIFamily = lo.ToPtr(family)
				nodeClass.Spec.AMISelectorTerms = terms
				nodeClass.Spec.Kubelet = kc
				ExpectApplied(ctx, env.Client, nodeClass)
				err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
				Expect(err).To(HaveOccurred())
				// Dropped fields can't be fixed by a requeue, so the failure must be terminal.
				Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonUnsupportedKubeletConfiguration))
			},
			// registryPullQPS is a valid upstream kubelet field Karpenter doesn't map, so it's a passthrough
			// field that only AL2023 honors.
			Entry("passthrough field on Bottlerocket", v1.AMIFamilyBottlerocket, []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}, v1.KubeletConfiguration{"registryPullQPS": v1.JSONValue(int32(10))}),
			Entry("passthrough field on Windows", v1.AMIFamilyWindows2022, []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}, v1.KubeletConfiguration{"registryPullQPS": v1.JSONValue(int32(10))}),
			// podsPerCore is a field Karpenter maps, but Bottlerocket has no setting to render it into.
			Entry("podsPerCore on Bottlerocket", v1.AMIFamilyBottlerocket, []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{PodsPerCore: lo.ToPtr[int32](10)})),
			// These families pass clusterDNS to a single-valued bootstrap parameter, so only the first
			// entry would reach the kubelet and the rest would be dropped without an error anywhere.
			Entry("multiple clusterDNS entries on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10", "10.0.0.11"}})),
			Entry("multiple clusterDNS entries on Bottlerocket", v1.AMIFamilyBottlerocket, []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10", "10.0.0.11"}})),
			Entry("multiple clusterDNS entries on Windows", v1.AMIFamilyWindows2022, []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10", "10.0.0.11"}})),
			Entry("clusterDNS with a single quote on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10' text"}})),
			Entry("clusterDNS with a double quote on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{`10.0.0.10"`}})),
			Entry("clusterDNS with a typographic quote on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10\u2019"}})),
			Entry("clusterDNS with a dollar sign on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"$10.0.0.10"}})),
			Entry("clusterDNS with a backtick on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10`"}})),
			Entry("clusterDNS with a semicolon on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10;"}})),
			Entry("clusterDNS with angle brackets on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"<10.0.0.10>"}})),
			Entry("clusterDNS with a slash on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.0/16"}})),
			Entry("clusterDNS with a newline on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10\n"}})),
			Entry("clusterDNS with a non-ASCII letter on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{Alias: "al2@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"d\u00e9"}})),
			Entry("clusterDNS with a single quote on Windows", v1.AMIFamilyWindows2022, []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10' text"}})),
			Entry("clusterDNS with angle brackets on Windows", v1.AMIFamilyWindows2022, []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}, test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"<10.0.0.10>"}})),
		)
		DescribeTable("should accept clusterDNS with",
			func(family string, terms []v1.AMISelectorTerm, clusterDNS ...string) {
				nodeClass.Spec.AMIFamily = lo.ToPtr(family)
				nodeClass.Spec.AMISelectorTerms = terms
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: clusterDNS})
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
			},
			Entry("an empty entry on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{ID: "ami-12345"}}, ""),
			Entry("an IPv4 address on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{ID: "ami-12345"}}, "10.0.0.10"),
			Entry("an IPv6 address on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{ID: "ami-12345"}}, "fd4b:121b:812b::a"),
			Entry("a zoned IPv6 address on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{ID: "ami-12345"}}, "fe80::a%eth0"),
			Entry("comma-separated addresses on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{ID: "ami-12345"}}, "fd4b:121b:812b::a, fd4b:121b:812b::b"),
			Entry("a hostname on AL2", v1.AMIFamilyAL2, []v1.AMISelectorTerm{{ID: "ami-12345"}}, "kube-dns.kube_system.svc"),
			Entry("an IPv4 address on Windows", v1.AMIFamilyWindows2022, []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}, "10.0.0.10"),
			Entry("an address range after an address on AL2023", v1.AMIFamilyAL2023, []v1.AMISelectorTerm{{Alias: "al2023@latest"}}, "10.0.0.10", "10.0.0.11/32"),
			Entry("an address range on Custom", v1.AMIFamilyCustom, []v1.AMISelectorTerm{{ID: "ami-12345"}}, "10.0.0.11/32"),
		)
		It("should accept multiple clusterDNS entries on AL2023, which renders the whole list", func() {
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2023@latest"}}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10", "10.0.0.11"}})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("should accept a single clusterDNS entry on a family that applies only one", func() {
			// The single-entry case is the common one, including Karpenter's own discovered default,
			// so the check above must not reject it.
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyBottlerocket)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10"}})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("should accept a passthrough field on AL2023, which renders the raw config through", func() {
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2023@latest"}}
			nodeClass.Spec.Kubelet = v1.KubeletConfiguration{"registryPullQPS": v1.JSONValue(int32(10))}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("should accept podsPerCore on AL2023", func() {
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2023@latest"}}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{PodsPerCore: lo.ToPtr[int32](10)})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("shouldn't flag fields the AMI family does apply", func() {
			// Bottlerocket maps maxPods and kubeReserved, so these must not be reported as dropped.
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyBottlerocket)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods:      lo.ToPtr(intstr.FromInt32(110)),
				KubeReserved: map[string]string{"cpu": "100m"},
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).ToNot(Equal(nodeclass.ConditionReasonUnsupportedKubeletConfiguration))
		})
		It("should exempt the Custom AMI family, which owns its own userdata", func() {
			nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyCustom)
			nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: "ami-12345"}}
			nodeClass.Spec.Kubelet = v1.KubeletConfiguration{"registryPullQPS": v1.JSONValue(int32(10))}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).ToNot(Equal(nodeclass.ConditionReasonUnsupportedKubeletConfiguration))
		})
	})
	Context("UserData size", func() {
		It("should surface an oversized user data rejection as UserDataSizeLimitExceeded", func() {
			awsEnv.EC2API.CreateLaunchTemplateBehavior.Error.Set(&smithy.GenericAPIError{
				Code:    awserrors.InvalidUserDataMalformedCode,
				Message: "User data is limited to 16384 bytes",
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonUserDataTooLarge))
		})
		It("should not surface a non-size InvalidUserData.Malformed rejection as UserDataSizeLimitExceeded", func() {
			// Same error code, but a format (base64) message. Mislabeling this would tell the user to shrink
			// user data that isn't too big, so it must surface as a generic request rejection instead.
			awsEnv.EC2API.CreateLaunchTemplateBehavior.Error.Set(&smithy.GenericAPIError{
				Code:    awserrors.InvalidUserDataMalformedCode,
				Message: "Invalid BASE64 encoding of user data.",
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonCreateLaunchTemplateValidationFailed))
		})
	})
	Context("Kubelet Expression Validation", func() {
		// Expressions are behind an alpha gate that is off by default, so every spec in this Context has to
		// opt in. The gate-off rejection path is covered separately below.
		BeforeEach(func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
		})
		// The compile-only check (validateKubeletExpressions) runs before the required-condition gate and
		// surfaces KubeletExpressionInvalid. The per-instance-type evaluation check runs after and surfaces
		// KubeletExpressionEvaluationFailed for expressions that compile but fail to evaluate.
		DescribeTable("should set KubeletExpressionInvalid when an expression fails to compile",
			func(kc v1.KubeletConfiguration) {
				nodeClass.Spec.Kubelet = kc
				ExpectApplied(ctx, env.Client, nodeClass)
				err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
				Expect(err).To(HaveOccurred())
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonKubeletExpressionInvalid))
			},
			Entry("maxPods with a syntax error", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods: lo.ToPtr(intstr.FromString("min(110,")),
			})),
			Entry("maxPods referencing an undefined variable", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods: lo.ToPtr(intstr.FromString("undefined_var + 1")),
			})),
			Entry("maxPods with a non-numeric (boolean) return type", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods: lo.ToPtr(intstr.FromString("vcpus > 4")),
			})),
			Entry("kubeReserved with a syntax error", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				KubeReserved: map[string]string{"cpu": "vcpus *"},
			})),
			Entry("systemReserved referencing an undefined variable", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				SystemReserved: map[string]string{"memory": "bogus_var * 1048576"},
			})),
		)
		It("should reject a loosely matched but invalid volumeSize CEL expression", func() {
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
				DeviceName: aws.String("/dev/xvda"),
				EBS:        &v1.BlockDevice{VolumeSize: aws.String("foo vcpus")},
			}}
			ExpectApplied(ctx, env.Client, nodeClass)
			err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
			Expect(err).To(HaveOccurred())
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonBlockDeviceMappingExpressionInvalid))
		})
		DescribeTable("should set KubeletExpressionEvaluationFailed when an expression compiles but fails evaluation",
			func(kc v1.KubeletConfiguration) {
				nodeClass.Spec.Kubelet = kc
				ExpectApplied(ctx, env.Client, nodeClass)
				err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
				Expect(err).To(HaveOccurred())
				// A genuine evaluation failure is unfixable without a spec change, so it must be terminal
				// (no requeue). This also guards the transient-cache carve-out from over-matching.
				Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonKubeletExpressionEvalFailed))
			},
			Entry("kubeReserved that evaluates to a negative value", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				KubeReserved: map[string]string{"cpu": "0 - 1"},
			})),
			Entry("systemReserved that divides by zero", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				SystemReserved: map[string]string{"memory": "1048576 / (vcpus - vcpus)"},
			})),
			Entry("maxPods that evaluates to a negative value (out of range)", test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods: lo.ToPtr(intstr.FromString("0 - 1")),
			})),
		)
		It("should succeed validation when all kubelet expressions are valid", func() {
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods:        lo.ToPtr(intstr.FromString("min(110, default_enis * (ips_per_eni - 1))")),
				KubeReserved:   map[string]string{"cpu": "max(60, vcpus * 30)"},
				SystemReserved: map[string]string{"memory": "max_pods * 11"},
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("should succeed validation of a volumeSize CEL expression when no NodePool references the NodeClass", func() {
			// Without a NodePool, the launch template dry-run falls back to synthetic instance types. Those must carry the
			// labels CEL variables are built from, or the expression is evaluated against random values and overflows.
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
				DeviceName: aws.String("/dev/xvdb"),
				EBS:        &v1.BlockDevice{VolumeSize: aws.String("vcpus * 10")},
			}}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("should succeed validation of a max_pods volumeSize CEL expression when no NodePool references the NodeClass", func() {
			// The synthetic fallback instance types must carry the real capacity, or max_pods evaluates as 0 in the dry-run.
			nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
				DeviceName: aws.String("/dev/xvdb"),
				EBS:        &v1.BlockDevice{VolumeSize: aws.String("max_pods")},
			}}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("should requeue instead of marking the NodeClass invalid when the instance-type cache is transiently empty", func() {
			// Simulate the instance-type cache not yet being hydrated (e.g. before the first UpdateInstanceTypes
			// refresh completes on startup). A valid expression should not be terminally failed in this case.
			reconciler := nodeclass.NewValidationReconciler(env.Clock, env.Client, cloudProvider, awsEnv.EC2API, awsEnv.AMIResolver, awsEnv.InstanceTypesProvider, awsEnv.LaunchTemplateProvider, awsEnv.ValidationCache, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
			for _, cond := range []string{
				v1.ConditionTypeAMIsReady,
				v1.ConditionTypeInstanceProfileReady,
				v1.ConditionTypeSecurityGroupsReady,
				v1.ConditionTypeSubnetsReady,
			} {
				nodeClass.StatusConditions().SetTrue(cond)
			}
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods: lo.ToPtr(intstr.FromString("min(110, default_enis * (ips_per_eni - 1))")),
			})
			awsEnv.InstanceTypesProvider.Reset()
			result, err := reconciler.Reconcile(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			//nolint:staticcheck
			Expect(result.Requeue).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).ToNot(Equal(nodeclass.ConditionReasonKubeletExpressionEvalFailed))
		})
	})
	Context("NodeClass CEL Feature Gate", func() {
		BeforeEach(func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(false)},
			}))
		})
		DescribeTable("should reject a NodeClass carrying a CEL expression while the gate is disabled",
			func(setExpression func()) {
				setExpression()
				ExpectApplied(ctx, env.Client, nodeClass)
				err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
				Expect(err).To(HaveOccurred())
				// Nothing the controller can do will make this succeed, so it must not requeue forever.
				Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonNodeClassCELDisabled))
				Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
			},
			Entry("maxPods", func() {
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
					MaxPods: lo.ToPtr(intstr.FromString("min(110, default_enis * (ips_per_eni - 1))")),
				})
			}),
			Entry("kubeReserved", func() {
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
					KubeReserved: map[string]string{"cpu": "max(60, vcpus * 30)"},
				})
			}),
			Entry("systemReserved", func() {
				nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
					SystemReserved: map[string]string{"memory": "max_pods * 11"},
				})
			}),
			Entry("volumeSize", func() {
				nodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{EBS: &v1.BlockDevice{VolumeSize: aws.String("vcpus * 10")}}}
			}),
		)
		It("should not reject static kubelet values while the gate is disabled", func() {
			// The gate only guards expressions -- integer maxPods and quantity-literal reservations must keep
			// working untouched for every user who never opts in.
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods:        lo.ToPtr(intstr.FromInt32(110)),
				KubeReserved:   map[string]string{"cpu": "100m"},
				SystemReserved: map[string]string{"memory": "100Mi"},
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("should accept expressions once the gate is enabled", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
				FeatureGates: test.FeatureGates{NodeClassCEL: lo.ToPtr(true)},
			}))
			nodeClass.Spec.Kubelet = test.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods: lo.ToPtr(intstr.FromString("min(110, default_enis * (ips_per_eni - 1))")),
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
	})
	Context("Authorization Validation", func() {
		DescribeTable(
			"NodeClass validation failure conditions",
			func(setupFn func(), reason string, expectedMessage string) {
				ExpectApplied(ctx, env.Client, nodeClass)
				setupFn()
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(reason))
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Message).To(Equal(expectedMessage))
				Expect(awsEnv.ValidationCache.Items()).To(HaveLen(1))

				// Even though we would succeed on the subsequent call, we should fail here because we hit the cache
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(reason))
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Message).To(Equal(expectedMessage))

				// After flushing the cache, we should succeed
				awsEnv.ValidationCache.Flush()
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
			},
			Entry("should update status condition as NotReady when CreateFleet unauthorized", func() {
				awsEnv.EC2API.CreateFleetBehavior.Error.Set(&smithy.GenericAPIError{
					Code: "UnauthorizedOperation",
				}, fake.MaxCalls(1))
			}, nodeclass.ConditionReasonCreateFleetAuthFailed,
				"Controller isn't authorized to call ec2:CreateFleet: User is not authorized to perform this operation because no identity-based policy allows it"),
			Entry("should update status condition as NotReady when RunInstances unauthorized", func() {
				awsEnv.EC2API.RunInstancesBehavior.Error.Set(&smithy.GenericAPIError{
					Code: "UnauthorizedOperation",
				}, fake.MaxCalls(4))
			}, nodeclass.ConditionReasonRunInstancesAuthFailed,
				"Controller isn't authorized to call ec2:RunInstances: User is not authorized to perform this operation because no identity-based policy allows it"),
			Entry("should update status condition as NotReady when CreateLaunchTemplate unauthorized", func() {
				awsEnv.EC2API.CreateLaunchTemplateBehavior.Error.Set(&smithy.GenericAPIError{
					Code: "UnauthorizedOperation",
				}, fake.MaxCalls(1))
			}, nodeclass.ConditionReasonCreateLaunchTemplateAuthFailed,
				"Controller isn't authorized to call ec2:CreateLaunchTemplate: User is not authorized to perform this operation because no identity-based policy allows it"),
			Entry("should include permission boundary detail in condition message when denied by permission boundary", func() {
				awsEnv.EC2API.CreateFleetBehavior.Error.Set(&smithy.GenericAPIError{
					Code:    "UnauthorizedOperation",
					Message: "You are not authorized to perform this operation with an explicit deny in a permissions boundary",
				}, fake.MaxCalls(1))
			}, nodeclass.ConditionReasonCreateFleetAuthFailed,
				"Controller isn't authorized to call ec2:CreateFleet: User is not authorized to perform this operation due to a permission boundary"),
			Entry("should include SCP detail in condition message when denied by service control policy", func() {
				awsEnv.EC2API.RunInstancesBehavior.Error.Set(&smithy.GenericAPIError{
					Code:    "UnauthorizedOperation",
					Message: "You are not authorized to perform this operation with an explicit deny in a service control policy",
				}, fake.MaxCalls(4))
			}, nodeclass.ConditionReasonRunInstancesAuthFailed,
				"Controller isn't authorized to call ec2:RunInstances: User is not authorized to perform this operation due to a service control policy"),
			Entry("should update status condition as NotReady when RunInstances rejects the request", func() {
				awsEnv.EC2API.RunInstancesBehavior.Error.Set(&smithy.GenericAPIError{
					Code:    "InvalidBlockDeviceMapping",
					Message: "Volume of size 2GB is smaller than snapshot 'snap-0123456789abcdef0', expect size>= 20GB",
				}, fake.MaxCalls(4))
			}, nodeclass.ConditionReasonRunInstancesValidationFailed,
				"EC2 rejected the ec2:RunInstances dry run: InvalidBlockDeviceMapping: Volume of size 2GB is smaller than snapshot 'snap-0123456789abcdef0', expect size>= 20GB"),
			Entry("should update status condition as NotReady when CreateFleet rejects the request", func() {
				awsEnv.EC2API.CreateFleetBehavior.Error.Set(&smithy.GenericAPIError{
					Code:    "InvalidParameterCombination",
					Message: "The parameter groupName cannot be used with the parameter subnet",
				}, fake.MaxCalls(1))
			}, nodeclass.ConditionReasonCreateFleetValidationFailed,
				"EC2 rejected the ec2:CreateFleet dry run: InvalidParameterCombination: The parameter groupName cannot be used with the parameter subnet"),
			Entry("should update status condition as NotReady when CreateLaunchTemplate rejects the request", func() {
				awsEnv.EC2API.CreateLaunchTemplateBehavior.Error.Set(&smithy.GenericAPIError{
					Code:    "InvalidParameterValue",
					Message: "Invalid value 'not-a-device' for BlockDeviceMapping.DeviceName",
				}, fake.MaxCalls(1))
			}, nodeclass.ConditionReasonCreateLaunchTemplateValidationFailed,
				"EC2 rejected the ec2:CreateLaunchTemplate request: InvalidParameterValue: Invalid value 'not-a-device' for BlockDeviceMapping.DeviceName"),
		)
		// Only a RunInstances dry run checks that the template exists
		It("should replace a cached launch template that a RunInstances dry run reports missing", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			staleIDs := lo.Map(lo.Values(awsEnv.LaunchTemplateCache.Items()), func(item cache.Item, _ int) string {
				return aws.ToString(item.Object.(ec2types.LaunchTemplate).LaunchTemplateId)
			})
			Expect(staleIDs).ToNot(BeEmpty())

			awsEnv.ValidationCache.Flush()
			awsEnv.EC2API.RunInstancesBehavior.Error.Set(&smithy.GenericAPIError{Code: "InvalidLaunchTemplateId.NotFound"}, fake.MaxCalls(4))
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			cachedIDs := lo.Map(lo.Values(awsEnv.LaunchTemplateCache.Items()), func(item cache.Item, _ int) string {
				return aws.ToString(item.Object.(ec2types.LaunchTemplate).LaunchTemplateId)
			})
			Expect(lo.Intersect(staleIDs, cachedIDs)).To(BeEmpty())

			awsEnv.ValidationCache.Flush()
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
			// Validation succeeded with a new template, not the stale one
			recoveredIDs := lo.Map(lo.Values(awsEnv.LaunchTemplateCache.Items()), func(item cache.Item, _ int) string {
				return aws.ToString(item.Object.(ec2types.LaunchTemplate).LaunchTemplateId)
			})
			Expect(recoveredIDs).ToNot(BeEmpty())
			Expect(lo.Intersect(staleIDs, recoveredIDs)).To(BeEmpty())
		})
		It("should requeue without failing validation when RunInstances returns a server error", func() {
			// EC2's deserializers don't set a fault on the errors they return, so a server error is only
			// recognizable by the status code of the response it was decoded from.
			awsEnv.EC2API.RunInstancesBehavior.Error.Set(&awshttp.ResponseError{
				ResponseError: &smithyhttp.ResponseError{
					Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 503}},
					Err:      &smithy.GenericAPIError{Code: "Unavailable", Message: "The service is unavailable. Please try again shortly."},
				},
			}, fake.MaxCalls(4))
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			// Requeued rather than recorded: neither the success nor the failure path leaves the
			// condition unknown with nothing cached.
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsUnknown()).To(BeTrue())
			Expect(awsEnv.ValidationCache.Items()).To(BeEmpty())
		})
		It("should requeue without failing validation when RunInstances is throttled", func() {
			awsEnv.EC2API.RunInstancesBehavior.Error.Set(&smithy.GenericAPIError{
				Code: "EC2ThrottledException",
			}, fake.MaxCalls(4))
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			// Requeued rather than recorded: neither the success nor the failure path leaves the
			// condition unknown with nothing cached.
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsUnknown()).To(BeTrue())
			Expect(awsEnv.ValidationCache.Items()).To(BeEmpty())
		})
		It("should return the error when RunInstances fails with a non-AWS error", func() {
			awsEnv.EC2API.RunInstancesBehavior.Error.Set(fmt.Errorf("connection reset by peer"), fake.MaxCalls(4))
			ExpectApplied(ctx, env.Client, nodeClass)
			_ = ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeFalse())
			Expect(awsEnv.ValidationCache.Items()).To(BeEmpty())
		})
		It("should succeed RunInstances validation when first subnet returns 500 but another subnet succeeds", func() {
			// Fail the first RunInstances call (first subnet) with a server error,
			// then let subsequent calls (remaining subnets) succeed via the default dry-run path
			awsEnv.EC2API.RunInstancesBehavior.Error.Set(fmt.Errorf("InternalError"), fake.MaxCalls(1))
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		})
		It("should set validation condition to false when spec.instanceProfile does not exist", func() {
			nodeClass.Spec.Role = ""
			nodeClass.Spec.InstanceProfile = lo.ToPtr("nonexistent-profile")
			nodeClass.Status.InstanceProfile = "nonexistent-profile"
			awsEnv.EC2API.RunInstancesBehavior.Error.Set(&smithy.GenericAPIError{
				Code:    "InvalidParameterValue",
				Message: "Value (nonexistent-profile) for parameter iamInstanceProfile.name is invalid. Invalid IAM Instance Profile name",
			}, fake.MaxCalls(4))
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonInstanceProfileNotFound))
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Message).To(ContainSubstring("nonexistent-profile"))
		})
		It("should requeue when instance profile not found with spec.role", func() {
			awsEnv.EC2API.RunInstancesBehavior.Error.Set(&smithy.GenericAPIError{
				Code:    "InvalidParameterValue",
				Message: "Value (test-profile) for parameter iamInstanceProfile.name is invalid. Invalid IAM Instance Profile name",
			}, fake.MaxCalls(4))
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			// With spec.role, we treat this as eventual consistency — validation stays unknown/unchanged, not false
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeFalse())
		})
		Context("Windows AMI Validation", func() {
			DescribeTable(
				"should fallback to static instance types when windows ami is used",
				func(family string, terms []v1.AMISelectorTerm, expectedAMIID string) {
					// Skip Windows 2025 on versions < 1.35
					if family == v1.AMIFamilyWindows2025 && version.MustParseGeneric(awsEnv.VersionProvider.Get(ctx)).Minor() < 35 {
						Skip("Windows 2025 requires EKS version 1.35+, current version: " + awsEnv.VersionProvider.Get(ctx))
					}
					nodeClass.Spec.AMIFamily = lo.ToPtr(family)
					nodeClass.Spec.AMISelectorTerms = terms
					ExpectApplied(ctx, env.Client, nodeClass)
					ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
					runInstancesInput := awsEnv.EC2API.RunInstancesBehavior.CalledWithInput.Pop()
					Expect(runInstancesInput.InstanceType).To(Equal(ec2types.InstanceTypeM5Large))
				},
				Entry("Windows2019 with m5.large", v1.AMIFamilyWindows2019, []v1.AMISelectorTerm{{Alias: "windows2019@latest"}}, "amd64-ami-id"),
				Entry("Windows2022 with m5.large", v1.AMIFamilyWindows2022, []v1.AMISelectorTerm{{Alias: "windows2022@latest"}}, "amd64-ami-id"),
				Entry("Windows2025 with m6g.large", v1.AMIFamilyWindows2025, []v1.AMISelectorTerm{{Alias: "windows2025@latest"}}, "arm64-ami-id"),
			)
		})
		Context("NodeClass Filtering", func() {
			It("should succeed validation using fallback instance types when NodePool requirements are incompatible with NodeClass AMI", func() {
				// AL2023 AMI Family is not compatible with a1 instance family
				nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
				nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2023@latest"}}

				nodePool := coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
							{
								Key:      v1.LabelInstanceFamily,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"a1"},
							},
						},
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				}}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)

				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())

				// Verify a fallback instance type is used for valdiation; not a1
				runInstancesInput := awsEnv.EC2API.RunInstancesBehavior.CalledWithInput.Pop()
				Expect(string(runInstancesInput.InstanceType)).ToNot(HavePrefix("a1"))
			})
			It("should succeed validation using fallback instance types with no NodePools and NodeClass network interface configs", func() {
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
					{
						NetworkCardIndex: 1,
						DeviceIndex:      0,
						InterfaceType:    v1.InterfaceTypeEFAOnly,
					},
				}
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)

				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())

				// Verify a fallback instance type is used for valdiation; not m5 / m6g
				runInstancesInput := awsEnv.EC2API.RunInstancesBehavior.CalledWithInput.Pop()
				Expect(string(runInstancesInput.InstanceType)).ToNot(HavePrefix("m5"))
				Expect(string(runInstancesInput.InstanceType)).ToNot(HavePrefix("m6g"))
			})
		})
		Context("No Compatible Instance Types", func() {
			It("should return an error rather than panic when no instance types are compatible with the NodeClass AMI", func() {
				// The NodeClass only resolves an x86_64 AMI
				awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{
					Images: []ec2types.Image{
						{
							Name:         lo.ToPtr("amd64-ami"),
							ImageId:      lo.ToPtr("amd64-ami-id"),
							CreationDate: lo.ToPtr(time.Time{}.Format(time.RFC3339)),
							Architecture: "x86_64",
							State:        ec2types.ImageStateAvailable,
						},
					},
				})
				nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
				nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: "amd64-ami-id"}}

				// The NodePool only allows arm64, so no instance type is compatible with both the NodePool and the AMI
				nodePool := coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
							{
								Key:      corev1.LabelArchStable,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{karpv1.ArchitectureArm64},
							},
						},
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				}}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
				Expect(err.Error()).To(ContainSubstring("no compatible instance types found for nodeclass and its nodepools"))

				// The other sub-reconcilers still ran, so their status was persisted on the NodeClass
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeAMIsReady).IsTrue()).To(BeTrue())
				Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeFalse())
			})
		})
		Context("Instance Type Prioritization Validation", func() {
			BeforeEach(func() {
				awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{
					Images: []ec2types.Image{
						{
							Name:         lo.ToPtr("amd64-ami"),
							ImageId:      lo.ToPtr("amd64-ami-id"),
							CreationDate: lo.ToPtr(time.Time{}.Format(time.RFC3339)),
							Architecture: "x86_64",
							State:        ec2types.ImageStateAvailable,
						},
						{
							Name:         lo.ToPtr("arm64-ami"),
							ImageId:      lo.ToPtr("arm64-ami-id"),
							CreationDate: lo.ToPtr(time.Time{}.Add(time.Minute).Format(time.RFC3339)),
							Architecture: "arm64",
							State:        ec2types.ImageStateAvailable,
						},
						{
							Name:         lo.ToPtr("amd64-nvidia-ami"),
							ImageId:      lo.ToPtr("amd64-nvidia-ami-id"),
							CreationDate: lo.ToPtr(time.Time{}.Add(2 * time.Minute).Format(time.RFC3339)),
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
				Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
				Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
			})
			It("should prioritize non-GPU instances", func() {
				nodePool := coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
							{
								Key:      corev1.LabelInstanceTypeStable,
								Operator: corev1.NodeSelectorOpIn,
								Values: []string{
									string(ec2types.InstanceTypeC6gLarge),
									string(ec2types.InstanceTypeG4dn8xlarge),
								},
							},
						},
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				}}})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				launchTemplateInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
				runInstancesInput := awsEnv.EC2API.RunInstancesBehavior.CalledWithInput.Pop()
				Expect(runInstancesInput.InstanceType).To(Equal(ec2types.InstanceTypeC6gLarge))
				Expect(launchTemplateInput.LaunchTemplateData.ImageId).To(PointTo(Equal("arm64-ami-id")))
			})
			It("should fallback to GPU instances when no non-GPU instances exist", func() {
				nodePool := coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
							{
								Key:      corev1.LabelInstanceTypeStable,
								Operator: corev1.NodeSelectorOpIn,
								Values: []string{
									string(ec2types.InstanceTypeG4dn8xlarge),
								},
							},
						},
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				}}})
				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				launchTemplateInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
				runInstancesInput := awsEnv.EC2API.RunInstancesBehavior.CalledWithInput.Pop()
				Expect(runInstancesInput.InstanceType).To(Equal(ec2types.InstanceTypeG4dn8xlarge))
				Expect(launchTemplateInput.LaunchTemplateData.ImageId).To(PointTo(Equal("amd64-nvidia-ami-id")))
			})
		})
		Context("Tenancy LaunchTemplate Authorization", func() {
			It("should validate using default tenancy if no linked nodepool exists", func() {
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				launchTemplateInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
				Expect(launchTemplateInput.LaunchTemplateData.Placement.Tenancy).To(Equal(ec2types.TenancyDefault))
			})
			It("should validates using default tenancy if unspecified ", func() {
				nodePool := coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{},
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				}}})

				ExpectApplied(ctx, env.Client, nodePool, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				launchTemplateInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
				Expect(launchTemplateInput.LaunchTemplateData.Placement.Tenancy).To(Equal(ec2types.TenancyDefault))
			})
			DescribeTable(
				"should validate with tenancy specified in nodepool",
				func(specified []ec2types.Tenancy, expectedTenancy ec2types.Tenancy) {
					values := []string{}
					for _, v := range specified {
						values = append(values, string(v))
					}
					nodePool := coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{
						Spec: karpv1.NodeClaimTemplateSpec{
							Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
								{
									Key:      v1.LabelInstanceTenancy,
									Operator: corev1.NodeSelectorOpIn,
									Values:   values,
								},
							},
							NodeClassRef: &karpv1.NodeClassReference{
								Group: object.GVK(nodeClass).Group,
								Kind:  object.GVK(nodeClass).Kind,
								Name:  nodeClass.Name,
							},
						},
					}}})

					ExpectApplied(ctx, env.Client, nodePool, nodeClass)
					ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
					launchTemplateInput := awsEnv.EC2API.CreateLaunchTemplateBehavior.CalledWithInput.Pop()
					Expect(launchTemplateInput.LaunchTemplateData.Placement.Tenancy).To(Equal(expectedTenancy))
				},
				Entry("when default specified",
					[]ec2types.Tenancy{ec2types.TenancyDefault},
					ec2types.TenancyDefault),
				Entry("when default and dedicated specified",
					[]ec2types.Tenancy{ec2types.TenancyDefault, ec2types.TenancyDedicated},
					ec2types.TenancyDedicated),
				Entry("when dedicated specified",
					[]ec2types.Tenancy{ec2types.TenancyDedicated},
					ec2types.TenancyDedicated))
		})
	})
	It("should not skip validation when new annotation is added", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(1))
		nodeClass.SetAnnotations(map[string]string{"testing": "validation"})
		ExpectApplied(ctx, env.Client, nodeClass)

		awsEnv.EC2API.Reset()
		// Resetting the fake deletes its launch templates, so drop the cached ones too
		awsEnv.LaunchTemplateCache.Flush()
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)

		Expect(awsEnv.EC2API.CreateFleetBehavior.Calls()).To(Equal(1))
		Expect(awsEnv.EC2API.RunInstancesBehavior.Calls()).To(Equal(1))
	})
	It("should clear the validation cache when the nodeclass is deleted", func() {
		controllerutil.AddFinalizer(nodeClass, v1.TerminationFinalizer)
		nodeClass.Spec.Tags = map[string]string{}
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsTrue()).To(BeTrue())
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(1))

		Expect(env.Client.Delete(ctx, nodeClass)).To(Succeed())
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		ExpectNotFound(ctx, env.Client, nodeClass)
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))
	})
	It("should pass validation when the validation controller is disabled", func() {
		controller = nodeclass.NewController(
			awsEnv.Clock,
			env.Client,
			cloudProvider,
			events.NewRecorder(&record.FakeRecorder{}),
			fake.DefaultRegion,
			awsEnv.SubnetProvider,
			awsEnv.SecurityGroupProvider,
			awsEnv.AMIProvider,
			awsEnv.InstanceProfileProvider,
			awsEnv.InstanceTypesProvider,
			awsEnv.LaunchTemplateProvider,
			awsEnv.CapacityReservationProvider,
			awsEnv.PlacementGroupProvider,
			awsEnv.RootVolumeProvider,
			awsEnv.EC2API,
			awsEnv.ValidationCache,
			awsEnv.RecreationCache,
			awsEnv.AMIResolver,
			awsEnv.CELEnvironment,
			true,
		)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsTrue()).To(BeTrue())
		// The cache still has an entry so we don't revalidate tags
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(1))
		// We shouldn't make any new calls when validation is disabled
		Expect(awsEnv.EC2API.CreateFleetBehavior.Calls()).To(Equal(0))
		Expect(awsEnv.EC2API.CreateLaunchTemplateBehavior.Calls()).To(Equal(0))
		Expect(awsEnv.EC2API.RunInstancesBehavior.Calls()).To(Equal(0))
	})
})
