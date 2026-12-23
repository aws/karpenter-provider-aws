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
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/arczonalshift"
	arczonalshifttypes "github.com/aws/aws-sdk-go-v2/service/arczonalshift/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/object"
	"github.com/samber/lo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/nodeclass"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

const deniedMessage = "User is not authorized to perform this operation because no identity-based policy allows it"

var _ = Describe("NodeClass In-Place Upgrade", func() {
	var instanceID string
	supported := &v1.InPlaceUpgrade{Supported: lo.ToPtr(true)}
	unknown := &v1.InPlaceUpgrade{}
	productCodes := &v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonProductCodes}
	snapshotNotReadable := &v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}
	unauthorized := func(message string) *v1.InPlaceUpgrade {
		return &v1.InPlaceUpgrade{Supported: lo.ToPtr(false), Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: message}
	}

	image := func(name string, arch ec2types.ArchitectureValues, snapshotID string, productCodes ...ec2types.ProductCode) ec2types.Image {
		img := ec2types.Image{
			Name:           aws.String(name),
			ImageId:        aws.String("ami-" + name),
			CreationDate:   aws.String(time.Now().Format(time.RFC3339)),
			Architecture:   arch,
			RootDeviceName: aws.String("/dev/xvda"),
			ProductCodes:   productCodes,
			Tags:           []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String(name)}},
			State:          ec2types.ImageStateAvailable,
		}
		if snapshotID != "" {
			img.BlockDeviceMappings = []ec2types.BlockDeviceMapping{{
				DeviceName: aws.String("/dev/xvda"),
				Ebs:        &ec2types.EbsBlockDevice{SnapshotId: aws.String(snapshotID)},
			}}
		}
		return img
	}
	marketplace := ec2types.ProductCode{ProductCodeId: aws.String("code"), ProductCodeType: ec2types.ProductCodeValuesMarketplace}
	setImages := func(images ...ec2types.Image) {
		awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{Images: images})
	}
	storeInstance := func(id string, state ec2types.InstanceStateName, zoneID string) {
		instance := ec2types.Instance{InstanceId: aws.String(id), State: &ec2types.InstanceState{Name: state}}
		if zoneID != "" {
			instance.Placement = &ec2types.Placement{AvailabilityZoneId: aws.String(zoneID)}
		}
		awsEnv.EC2API.Instances.Store(id, instance)
	}
	applyNodeClaim := func(id string) {
		ExpectApplied(ctx, env.Client, coretest.NodeClaim(karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{karpv1.NodePoolLabelKey: "default"}},
			Spec: karpv1.NodeClaimSpec{
				NodeClassRef: &karpv1.NodeClassReference{
					Group: object.GVK(nodeClass).Group,
					Kind:  object.GVK(nodeClass).Kind,
					Name:  nodeClass.Name,
				},
			},
			Status: karpv1.NodeClaimStatus{ProviderID: fake.ProviderID(id)},
		}))
	}
	shiftZone := func(zoneID string) {
		awsEnv.ARCZonalShiftAPI.GetManagedResourceBehavior.Output.Set(&arczonalshift.GetManagedResourceOutput{
			ZonalShifts: []arczonalshifttypes.ZonalShiftInResource{{
				AwayFrom:      aws.String(zoneID),
				ExpiryTime:    aws.Time(awsEnv.Clock.Now().Add(time.Hour)),
				AppliedStatus: arczonalshifttypes.AppliedStatusApplied,
			}},
		})
		Expect(awsEnv.ZonalShiftProvider.UpdateZonalShifts(ctx)).To(Succeed())
	}
	reconcileWith := func(dryRunDisabled bool) reconcile.Result {
		GinkgoHelper()
		_, err := nodeclass.NewAMIReconciler(awsEnv.Clock, awsEnv.AMIProvider).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		result, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, env.Client, cloudProvider, awsEnv.AMIProvider, awsEnv.EC2API,
			awsEnv.ZonalShiftProvider, awsEnv.ValidationCache, dryRunDisabled).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		return result
	}
	reconcileInPlace := func() reconcile.Result {
		GinkgoHelper()
		return reconcileWith(false)
	}
	// results drops lastTransitionTime, which the lastTransitionTime tests check on their own.
	results := func() map[string]*v1.InPlaceUpgrade {
		GinkgoHelper()
		Expect(nodeClass.Status.AMIs).ToNot(BeEmpty())
		return lo.SliceToMap(nodeClass.Status.AMIs, func(ami v1.AMI) (string, *v1.InPlaceUpgrade) {
			if ami.InPlaceUpgrade == nil {
				return ami.ID, nil
			}
			result := *ami.InPlaceUpgrade
			result.LastTransitionTime = metav1.Time{}
			return ami.ID, &result
		})
	}
	lastTransitionTimes := func() map[string]time.Time {
		return lo.SliceToMap(nodeClass.Status.AMIs, func(ami v1.AMI) (string, time.Time) {
			return ami.ID, ami.InPlaceUpgrade.LastTransitionTime.Time
		})
	}

	BeforeEach(func() {
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{RebootForDrift: lo.ToPtr(true)}}))
		nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceRootVolume)
		nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Tags: map[string]string{"*": "*"}}}
		nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
		setImages(
			image("amd64", ec2types.ArchitectureValuesX8664, "snap-amd64"),
			image("arm64", ec2types.ArchitectureValuesArm64, "snap-arm64"),
		)
		instanceID = fake.InstanceID()
		storeInstance(instanceID, ec2types.InstanceStateNameRunning, "")
		applyNodeClaim(instanceID)
	})

	It("should support in-place upgrades to every AMI when every check passes", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": supported}))
		Expect(nodeClass.StatusConditions().Root().IsTrue()).To(BeTrue())

		Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(2))
		amiIDs := lo.Map(nodeClass.Status.AMIs, func(ami v1.AMI, _ int) string { return ami.ID })
		for range amiIDs {
			input := awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop()
			Expect(lo.FromPtr(input.DryRun)).To(BeTrue())
			Expect(lo.FromPtr(input.InstanceId)).To(Equal(instanceID))
			Expect(amiIDs).To(ContainElement(lo.FromPtr(input.ImageId)))
			Expect(input.TagSpecifications).To(HaveLen(1))
			Expect(input.TagSpecifications[0].ResourceType).To(Equal(ec2types.ResourceTypeReplaceRootVolumeTask))
			Expect(input.TagSpecifications[0].Tags).To(ContainElements(
				ec2types.Tag{Key: aws.String("kubernetes.io/cluster/test-cluster"), Value: aws.String("owned")},
				ec2types.Tag{Key: aws.String(karpv1.NodePoolLabelKey), Value: aws.String("default")},
			))
		}
		Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(1))
		describeTasks := awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Pop()
		Expect(lo.FromPtr(describeTasks.DryRun)).To(BeTrue())
		Expect(describeTasks.Filters).To(ConsistOf(ec2types.Filter{Name: aws.String("instance-id"), Values: []string{instanceID}}))
		Expect(awsEnv.EC2API.DescribeSnapshotsBehavior.CalledWithInput.Pop().DryRun).To(BeNil())
	})
	It("should requeue after 5 minutes when every check completes", func() {
		Expect(reconcileInPlace()).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Minute}))
	})
	DescribeTable("should clear every result",
		func(setupFn func()) {
			setupFn()
			nodeClass.Status.AMIs = []v1.AMI{
				{ID: "ami-amd64", InPlaceUpgrade: supported},
				{ID: "ami-arm64", InPlaceUpgrade: productCodes},
			}
			result, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, env.Client, cloudProvider, awsEnv.AMIProvider, awsEnv.EC2API,
				awsEnv.ZonalShiftProvider, awsEnv.ValidationCache, false).Reconcile(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": nil, "ami-arm64": nil}))
			Expect(awsEnv.EC2API.DescribeSnapshotsBehavior.Calls()).To(Equal(0))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
		},
		Entry("when the RebootForDrift feature gate is disabled", func() {
			ctx = options.ToContext(ctx, test.Options())
		}),
		Entry("when amiDriftPolicy is ReplaceInstance", func() {
			nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceInstance)
		}),
	)
	It("should not report results through the EC2NodeClass controller when amiDriftPolicy is ReplaceInstance", func() {
		nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceInstance)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": nil, "ami-arm64": nil}))
		Expect(awsEnv.EC2API.DescribeSnapshotsBehavior.Calls()).To(Equal(0))
		Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
	})
	Context("AMI-level checks", func() {
		It("should reject AMIs with product codes without describing their snapshots or dry running them", func() {
			setImages(
				image("amd64", ec2types.ArchitectureValuesX8664, "snap-amd64"),
				image("arm64", ec2types.ArchitectureValuesArm64, "snap-arm64", marketplace),
			)
			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": productCodes}))
			Expect(awsEnv.EC2API.DescribeSnapshotsBehavior.CalledWithInput.Pop().Filters[0].Values).To(ConsistOf("snap-amd64"))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))
			Expect(lo.FromPtr(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop().ImageId)).To(Equal("ami-amd64"))
		})
		It("should reject AMIs whose root snapshot isn't readable", func() {
			awsEnv.EC2API.DescribeSnapshotsBehavior.Output.Set(&ec2.DescribeSnapshotsOutput{
				Snapshots: []ec2types.Snapshot{{SnapshotId: aws.String("snap-amd64")}},
			})
			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": snapshotNotReadable}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))
		})
		It("should reject AMIs without a root snapshot", func() {
			setImages(
				image("amd64", ec2types.ArchitectureValuesX8664, "snap-amd64"),
				image("arm64", ec2types.ArchitectureValuesArm64, ""),
			)
			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": snapshotNotReadable}))
		})
		It("should describe each root snapshot once with a snapshot-id filter", func() {
			setImages(
				image("amd64", ec2types.ArchitectureValuesX8664, "snap-shared"),
				image("arm64", ec2types.ArchitectureValuesArm64, "snap-shared"),
			)
			reconcileInPlace()
			Expect(awsEnv.EC2API.DescribeSnapshotsBehavior.CalledWithInput.Len()).To(Equal(1))
			input := awsEnv.EC2API.DescribeSnapshotsBehavior.CalledWithInput.Pop()
			Expect(input.SnapshotIds).To(BeEmpty())
			Expect(input.Filters).To(HaveLen(1))
			Expect(lo.FromPtr(input.Filters[0].Name)).To(Equal("snapshot-id"))
			Expect(input.Filters[0].Values).To(ConsistOf("snap-shared"))
		})
		It("should check AMIs again on every reconcile", func() {
			reconcileInPlace()
			awsEnv.EC2API.DescribeSnapshotsBehavior.Output.Set(&ec2.DescribeSnapshotsOutput{})
			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": snapshotNotReadable, "ami-arm64": snapshotNotReadable}))
			Expect(awsEnv.EC2API.DescribeSnapshotsBehavior.Calls()).To(Equal(2))
		})
		It("should mark AMIs without product codes unauthorized when DescribeSnapshots is denied", func() {
			setImages(
				image("amd64", ec2types.ArchitectureValuesX8664, "snap-amd64"),
				image("arm64", ec2types.ArchitectureValuesArm64, "snap-arm64", marketplace),
			)
			awsEnv.EC2API.DescribeSnapshotsBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"})
			Expect(reconcileInPlace()).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Minute}))
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{
				"ami-amd64": unauthorized("Controller isn't authorized to call ec2:DescribeSnapshots: " + deniedMessage),
				"ami-arm64": productCodes,
			}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))

			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": productCodes}))
		})
	})
	Context("Dry runs", func() {
		DescribeTable("should mark every AMI unauthorized with a message naming the denied call, without blocking launches",
			func(setupFn func(), expectedMessage string) {
				ExpectApplied(ctx, env.Client, nodeClass)
				setupFn()
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": unauthorized(expectedMessage), "ami-arm64": unauthorized(expectedMessage)}))
				Expect(nodeClass.StatusConditions().Root().IsTrue()).To(BeTrue())

				// The denial is cached, so it holds even once the call would succeed.
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Reset()
				awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Reset()
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": unauthorized(expectedMessage), "ami-arm64": unauthorized(expectedMessage)}))

				awsEnv.ValidationCache.Flush()
				ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": supported}))
			},
			Entry("CreateReplaceRootVolumeTask", func() {
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"}, fake.MaxCalls(0))
			}, "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask: "+deniedMessage),
			Entry("DescribeReplaceRootVolumeTasks", func() {
				awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"}, fake.MaxCalls(0))
			}, "Controller isn't authorized to call ec2:DescribeReplaceRootVolumeTasks: "+deniedMessage),
		)
		It("should name the tagging permissions when CreateReplaceRootVolumeTask is only denied with the task tags", func() {
			setImages(image("amd64", ec2types.ArchitectureValuesX8664, "snap-amd64"))
			// Only the first dry run, which carries the task tags, is denied.
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"}, fake.MaxCalls(1))
			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": unauthorized(
				"Controller isn't authorized to tag the replace-root-volume-task it creates (ec2:CreateTags with " +
					"ec2:CreateAction=CreateReplaceRootVolumeTask, and ec2:CreateReplaceRootVolumeTask on replace-root-volume-task/* " +
					"with the cluster's request tags): " + deniedMessage,
			)}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop().TagSpecifications).To(BeEmpty())
		})
		It("should keep AMIs that fail an AMI-level check unsupported for that check", func() {
			awsEnv.EC2API.DescribeSnapshotsBehavior.Output.Set(&ec2.DescribeSnapshotsOutput{})
			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": snapshotNotReadable, "ami-arm64": snapshotNotReadable}))
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
		})
		It("should keep the AMI-level results without dry runs until the EC2NodeClass has a running instance", func() {
			storeInstance(instanceID, ec2types.InstanceStateNamePending, "")
			Expect(reconcileInPlace()).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Minute}))
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": supported}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
		})
		It("should skip instances in a zonal-shifted zone", func() {
			storeInstance(instanceID, ec2types.InstanceStateNameRunning, "tstz1-1a")
			shiftZone("tstz1-1a")
			Expect(reconcileInPlace()).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Minute}))
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": supported}))
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
		})
		It("should dry run against a running instance outside the zonal-shifted zone", func() {
			storeInstance(instanceID, ec2types.InstanceStateNameRunning, "tstz1-1a")
			unshiftedID := fake.InstanceID()
			storeInstance(unshiftedID, ec2types.InstanceStateNameRunning, "tstz1-1b")
			applyNodeClaim(unshiftedID)
			shiftZone("tstz1-1a")
			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": supported}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(2))
			for range 2 {
				Expect(lo.FromPtr(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop().InstanceId)).To(Equal(unshiftedID))
			}
		})
		It("should skip dry runs but keep the AMI-level checks when dry runs are disabled", func() {
			awsEnv.EC2API.DescribeSnapshotsBehavior.Output.Set(&ec2.DescribeSnapshotsOutput{
				Snapshots: []ec2types.Snapshot{{SnapshotId: aws.String("snap-amd64")}},
			})
			Expect(reconcileWith(true)).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Minute}))
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": snapshotNotReadable}))
			Expect(awsEnv.EC2API.DescribeSnapshotsBehavior.Calls()).To(Equal(1))
			Expect(awsEnv.EC2API.DescribeInstancesBehavior.Calls()).To(Equal(0))
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
		})
	})
	Context("Last transition time", func() {
		It("should keep lastTransitionTime while the result is unchanged and update it when the result changes", func() {
			first := awsEnv.Clock.Now()
			reconcileInPlace()
			Expect(lastTransitionTimes()).To(Equal(map[string]time.Time{"ami-amd64": first, "ami-arm64": first}))

			awsEnv.Clock.Step(time.Minute)
			reconcileInPlace()
			Expect(lastTransitionTimes()).To(Equal(map[string]time.Time{"ami-amd64": first, "ami-arm64": first}))

			awsEnv.Clock.Step(time.Minute)
			awsEnv.EC2API.DescribeSnapshotsBehavior.Output.Set(&ec2.DescribeSnapshotsOutput{
				Snapshots: []ec2types.Snapshot{{SnapshotId: aws.String("snap-amd64")}},
			})
			reconcileInPlace()
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": snapshotNotReadable}))
			Expect(lastTransitionTimes()).To(Equal(map[string]time.Time{"ami-amd64": first, "ami-arm64": awsEnv.Clock.Now()}))
		})
		It("should persist lastTransitionTime through the EC2NodeClass controller", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			first := lastTransitionTimes()["ami-amd64"]
			Expect(first).To(BeTemporally("~", awsEnv.Clock.Now(), time.Second))

			awsEnv.Clock.Step(time.Minute)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(lastTransitionTimes()["ami-amd64"]).To(BeTemporally("==", first))
		})
	})
	Context("Failing checks", func() {
		BeforeEach(func() {
			setImages(
				image("amd64", ec2types.ArchitectureValuesX8664, "snap-amd64"),
				image("arm64", ec2types.ArchitectureValuesArm64, "snap-arm64", marketplace),
			)
		})
		DescribeTable("should mark the AMIs whose checks didn't complete unknown and retry in a minute, without an error",
			func(setupFn func()) {
				first := awsEnv.Clock.Now()
				reconcileInPlace()
				Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": productCodes}))

				awsEnv.Clock.Step(time.Minute)
				awsEnv.ValidationCache.Flush()
				setupFn()
				Expect(reconcileInPlace()).To(Equal(reconcile.Result{RequeueAfter: time.Minute}))
				Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": unknown, "ami-arm64": productCodes}))
				Expect(lastTransitionTimes()).To(Equal(map[string]time.Time{"ami-amd64": awsEnv.Clock.Now(), "ami-arm64": first}))
			},
			Entry("DescribeInstances fails", func() {
				awsEnv.EC2API.DescribeInstancesBehavior.Error.Set(fmt.Errorf("unable to describe instances"))
			}),
			Entry("DescribeReplaceRootVolumeTasks is throttled", func() {
				awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded"})
			}),
			Entry("CreateReplaceRootVolumeTask returns a server error", func() {
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "InternalError", Fault: smithy.FaultServer})
			}),
			Entry("CreateReplaceRootVolumeTask returns an unexpected error", func() {
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(fmt.Errorf("unexpected error"))
			}),
			Entry("the EC2NodeClass has invalid tags", func() {
				nodeClass.Spec.Tags = map[string]string{karpv1.NodePoolLabelKey: "invalid"}
			}),
		)
		It("should mark the AMIs that need the snapshot check unknown and retry in a minute when DescribeSnapshots fails", func() {
			first := awsEnv.Clock.Now()
			reconcileInPlace()
			awsEnv.Clock.Step(time.Minute)
			awsEnv.EC2API.DescribeSnapshotsBehavior.Error.Set(fmt.Errorf("unable to describe snapshots"))
			Expect(reconcileInPlace()).To(Equal(reconcile.Result{RequeueAfter: time.Minute}))
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": unknown, "ami-arm64": productCodes}))
			Expect(lastTransitionTimes()).To(Equal(map[string]time.Time{"ami-amd64": awsEnv.Clock.Now(), "ami-arm64": first}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))

			Expect(reconcileInPlace()).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Minute}))
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": supported, "ami-arm64": productCodes}))
		})
		It("should not back off AMI resolution through the EC2NodeClass controller", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			awsEnv.EC2API.DescribeSnapshotsBehavior.Error.Set(fmt.Errorf("unable to describe snapshots"))
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(results()).To(Equal(map[string]*v1.InPlaceUpgrade{"ami-amd64": unknown, "ami-arm64": productCodes}))
			Expect(nodeClass.StatusConditions().IsTrue(v1.ConditionTypeAMIsReady)).To(BeTrue())
		})
	})
})
