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
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/nodeclass"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("NodeClass InPlaceUpgrade Status Controller", func() {
	var snapshotAPI *fake.SnapshotAPI
	var inPlaceController *nodeclass.Controller
	var amd64Image, arm64Image ec2types.Image

	image := func(id, arch, snapshotID string) ec2types.Image {
		return ec2types.Image{
			Name:           aws.String(fmt.Sprintf("amazon-eks-node-al2023-%s-standard-1.33-v20251101", arch)),
			ImageId:        aws.String(id),
			CreationDate:   aws.String(time.Now().Format(time.RFC3339)),
			Architecture:   ec2types.ArchitectureValues(arch),
			State:          ec2types.ImageStateAvailable,
			RootDeviceName: aws.String("/dev/xvda"),
			BlockDeviceMappings: []ec2types.BlockDeviceMapping{
				{DeviceName: aws.String("/dev/xvda"), Ebs: &ec2types.EbsBlockDevice{SnapshotId: aws.String(snapshotID)}},
				{DeviceName: aws.String("/dev/xvdb"), Ebs: &ec2types.EbsBlockDevice{SnapshotId: aws.String("snap-data")}},
			},
			Tags: []ec2types.Tag{{Key: aws.String("rvr"), Value: aws.String("true")}},
		}
	}
	setImages := func(images ...ec2types.Image) {
		awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{Images: images})
		awsEnv.AMICache.Flush()
	}
	inPlaceUpgrade := func(id string) *v1.InPlaceUpgrade {
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		ami, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == id })
		Expect(ok).To(BeTrue(), "ami %s isn't in status.amis", id)
		return ami.InPlaceUpgrade
	}
	newController := func() *nodeclass.Controller {
		return nodeclass.NewController(awsEnv.Clock, env.Client, cloudProvider, events.NewRecorder(&record.FakeRecorder{}), fake.DefaultRegion,
			awsEnv.SubnetProvider, awsEnv.SecurityGroupProvider, awsEnv.AMIProvider, awsEnv.InstanceProfileProvider, awsEnv.InstanceTypesProvider,
			awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.EC2API, awsEnv.ValidationCache,
			awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
	}

	withGates := func(ctx context.Context, replaceRootVolume, inPlaceDrift bool) context.Context {
		ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{
			ReservedCapacity: lo.ToPtr(true),
			InPlaceDrift:     lo.ToPtr(inPlaceDrift),
		}}))
		return options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReplaceRootVolume: lo.ToPtr(replaceRootVolume)}}))
	}

	BeforeEach(func() {
		ctx = withGates(ctx, true, true)
		snapshotAPI = awsEnv.EC2API.Snapshots
		inPlaceController = newController()
		nodeClass = test.EC2NodeClass(v1.EC2NodeClass{
			Spec: v1.EC2NodeClassSpec{
				AMIFamily:        lo.ToPtr(v1.AMIFamilyAL2023),
				AMISelectorTerms: []v1.AMISelectorTerm{{Tags: map[string]string{"rvr": "true"}}},
				AMIDriftAction:   lo.ToPtr(v1.AMIDriftActionReplaceRootVolume),
			},
		})
		amd64Image = image("ami-amd64", "x86_64", "snap-amd64")
		arm64Image = image("ami-arm64", "arm64", "snap-arm64")
		snapshotAPI.SetReadable("snap-amd64")
		snapshotAPI.SetReadable("snap-arm64")
		setImages(amd64Image, arm64Image)
	})

	DescribeTable("should leave inPlaceUpgrade unset unless amiDriftAction is ReplaceRootVolume",
		func(action *v1.AMIDriftAction) {
			nodeClass.Spec.AMIDriftAction = action
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			// An unset action is treated as ReplaceNode and isn't defaulted.
			Expect(nodeClass.Spec.AMIDriftAction).To(Equal(action))
			Expect(nodeClass.Status.AMIs).To(HaveLen(2))
			for _, ami := range nodeClass.Status.AMIs {
				Expect(ami.InPlaceUpgrade).To(BeNil())
			}
			Expect(snapshotAPI.CallCount()).To(Equal(0))
		},
		Entry("ReplaceNode", lo.ToPtr(v1.AMIDriftActionReplaceNode)),
		Entry("unset", nil),
	)
	It("should clear inPlaceUpgrade when amiDriftAction is switched back to ReplaceNode", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).ToNot(BeNil())
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(BeNil())
		Expect(inPlaceUpgrade("ami-arm64")).To(BeNil())
	})
	It("should mark AMIs with readable root snapshots as supported", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(snapshotAPI.Calls).To(HaveLen(1))
		input := snapshotAPI.Calls[0]
		// No restorable-by or owner values, so public snapshots are returned too, and no SnapshotIds, which would
		// fail the whole call when one snapshot isn't visible.
		Expect(input.RestorableByUserIds).To(BeEmpty())
		Expect(input.OwnerIds).To(BeEmpty())
		Expect(input.SnapshotIds).To(BeEmpty())
		Expect(input.Filters).To(HaveLen(1))
		Expect(aws.ToString(input.Filters[0].Name)).To(Equal("snapshot-id"))
		Expect(input.Filters[0].Values).To(ConsistOf("snap-amd64", "snap-arm64"))
	})
	It("should check the root device's snapshot, not other volumes in the AMI", func() {
		snapshotAPI.SetReadable("snap-data")
		delete(snapshotAPI.Snapshots, "snap-amd64")
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}))
		Expect(inPlaceUpgrade("ami-arm64").Supported).To(BeTrue())
	})
	DescribeTable("should check the root snapshot of every AMI, public or private",
		func(public bool, visibility string, expected *v1.InPlaceUpgrade) {
			arm64Image.Public = aws.Bool(public)
			setImages(amd64Image, arm64Image)
			switch visibility {
			case "public":
				snapshotAPI.SetPublic("snap-arm64")
			case "shared":
				snapshotAPI.SetReadable("snap-arm64")
			default:
				delete(snapshotAPI.Snapshots, "snap-arm64")
			}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(expected))
			Expect(inPlaceUpgrade("ami-amd64").Supported).To(BeTrue())
			Expect(snapshotAPI.Calls).To(HaveLen(1))
			Expect(snapshotAPI.Calls[0].Filters[0].Values).To(ContainElement("snap-arm64"))
		},
		Entry("public AMI with a public snapshot", true, "public", &v1.InPlaceUpgrade{Supported: true}),
		Entry("public AMI with a snapshot that isn't shared", true, "unshared", &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}),
		Entry("private AMI with a public snapshot", false, "public", &v1.InPlaceUpgrade{Supported: true}),
		Entry("private AMI with a shared snapshot", false, "shared", &v1.InPlaceUpgrade{Supported: true}),
		Entry("private AMI with a snapshot that isn't shared", false, "unshared", &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}),
	)
	DescribeTable("should judge each AMI's own attributes",
		func(mutated string, mutate func(), expected *v1.InPlaceUpgrade) {
			mutate()
			setImages(amd64Image, arm64Image)
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade(mutated)).To(Equal(expected))
			Expect(inPlaceUpgrade(lo.Ternary(mutated == "ami-amd64", "ami-arm64", "ami-amd64")).Supported).To(BeTrue())
		},
		Entry("SnapshotNotReadable without an EBS root snapshot", "ami-amd64", func() { amd64Image.RootDeviceName = aws.String("/dev/sda1") },
			&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}),
		Entry("ProductCodes with Marketplace product codes", "ami-amd64", func() {
			amd64Image.ProductCodes = []ec2types.ProductCode{{ProductCodeId: aws.String("abc123"), ProductCodeType: ec2types.ProductCodeValuesMarketplace}}
		}, &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonProductCodes}),
		// The NitroTPM rule depends on the instance, so a NitroTPM AMI stays supported here.
		Entry("supported with NitroTPM", "ami-arm64", func() { arm64Image.TpmSupport = ec2types.TpmSupportValuesV20 },
			&v1.InPlaceUpgrade{Supported: true}),
	)
	DescribeTable("should check AMIs of every AMI family the same way",
		func(family string, platform ec2types.PlatformValues) {
			nodeClass.Spec.AMIFamily = lo.ToPtr(family)
			amd64Image.Platform = platform
			arm64Image.Platform = platform
			setImages(amd64Image, arm64Image)
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(snapshotAPI.CallCount()).To(Equal(1))
		},
		Entry("Windows2022 with a Windows image", v1.AMIFamilyWindows2022, ec2types.PlatformValuesWindows),
		Entry("Custom with a Linux image", v1.AMIFamilyCustom, ec2types.PlatformValues("")),
	)
	It("should report Unknown and keep discovering AMIs when DescribeSnapshots fails", func() {
		snapshotAPI.Error = fmt.Errorf("throttled")
		ExpectApplied(ctx, env.Client, nodeClass)
		result := ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(result.RequeueAfter).To(BeNumerically("<=", time.Minute))
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.Status.AMIs).To(HaveLen(2))
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeAMIsReady).IsTrue()).To(BeTrue())
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
	})
	It("should report Unknown and keep status.amis when the AMIs can't be listed", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		// The AMI reconciler normally leaves the list cached; drop it so the in-place reconciler's own List fails.
		awsEnv.AMICache.Flush()
		awsEnv.EC2API.NextError.Set(fmt.Errorf("throttled"))
		result, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(time.Minute))
		Expect(nodeClass.Status.AMIs).To(HaveLen(2))
		for _, ami := range nodeClass.Status.AMIs {
			Expect(ami.InPlaceUpgrade).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "describing the AMI failed"}))
		}
	})
	It("should read the AMI attributes from the AMI list without describing the AMIs again", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		// The selector is by tag, so the only DescribeImages calls are the AMI reconciler's, none by image ID.
		inputs := awsEnv.EC2API.CalledWithDescribeImagesInput.Len()
		Expect(inputs).To(BeNumerically(">", 0))
		for range inputs {
			input := awsEnv.EC2API.CalledWithDescribeImagesInput.Pop()
			Expect(lo.ContainsBy(input.Filters, func(f ec2types.Filter) bool { return aws.ToString(f.Name) == "image-id" })).To(BeFalse())
		}
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(awsEnv.EC2API.CalledWithDescribeImagesInput.Len()).To(Equal(0))
	})
	It("should cache snapshot results across reconciles", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		calls := snapshotAPI.CallCount()
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(snapshotAPI.CallCount()).To(Equal(calls))
	})
	It("should not patch the EC2NodeClass status when the result doesn't change", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		resourceVersion := nodeClass.ResourceVersion
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(ExpectExists(ctx, env.Client, nodeClass).ResourceVersion).To(Equal(resourceVersion))
	})
	It("should keep inPlaceUpgrade across the AMI reconciler rebuilding status.amis", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		// A new arm64 image replaces the old one; the amd64 entry keeps its result through the rebuild.
		newArm64 := image("ami-arm64-new", "arm64", "snap-arm64")
		newArm64.CreationDate = aws.String(time.Now().Add(time.Hour).Format(time.RFC3339))
		setImages(amd64Image, arm64Image, newArm64)
		_, err := nodeclass.NewAMIReconciler(awsEnv.Clock, awsEnv.AMIProvider).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		amd64, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-amd64" })
		Expect(ok).To(BeTrue())
		Expect(amd64.InPlaceUpgrade).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		arm64, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-arm64-new" })
		Expect(ok).To(BeTrue())
		Expect(arm64.InPlaceUpgrade).To(BeNil())
		Expect(lo.ContainsBy(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-arm64" })).To(BeFalse())
		// The full controller then fills in the new entry.
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-arm64-new").Supported).To(BeTrue())
	})
	It("should set the result on every status.amis entry for an AMI with several requirement sets", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		nodeClass.Status.AMIs = []v1.AMI{
			{ID: "ami-amd64", Requirements: []corev1.NodeSelectorRequirement{{Key: v1.LabelInstanceGPUCount, Operator: corev1.NodeSelectorOpExists}}},
			{ID: "ami-amd64", Requirements: []corev1.NodeSelectorRequirement{{Key: v1.LabelInstanceAcceleratorCount, Operator: corev1.NodeSelectorOpExists}}},
		}
		_, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClass.Status.AMIs[0].InPlaceUpgrade).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(nodeClass.Status.AMIs[1].InPlaceUpgrade).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
	})

	DescribeTable("should mark only the AMI whose root snapshot ID EC2 doesn't recognize as SnapshotNotReadable, in one call",
		func(snapshotID string) {
			arm64Image = image("ami-arm64", "arm64", snapshotID)
			setImages(amd64Image, arm64Image)
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}))
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(snapshotAPI.Calls).To(HaveLen(1))
			Expect(snapshotAPI.Calls[0].SnapshotIds).To(BeEmpty())
		},
		Entry("well formed but unknown", "snap-0123456789abcdef0"),
		Entry("malformed", "not-a-snap"),
	)
	It("should split more than 200 snapshot IDs across calls, filtering by snapshot-id and never listing SnapshotIds", func() {
		amis := lo.Times(201, func(i int) amifamily.AMI {
			snapshotAPI.SetReadable(fmt.Sprintf("snap-%03d", i))
			return amifamily.AMI{AmiID: fmt.Sprintf("ami-%03d", i), RootSnapshotID: fmt.Sprintf("snap-%03d", i)}
		})
		nodeClass.Status.AMIs = lo.Map(amis, func(ami amifamily.AMI, _ int) v1.AMI { return v1.AMI{ID: ami.AmiID} })
		_, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, events.NewRecorder(&record.FakeRecorder{}), listedAMIs{amis: amis}, awsEnv.EC2API).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		for _, ami := range nodeClass.Status.AMIs {
			Expect(ami.InPlaceUpgrade).To(Equal(&v1.InPlaceUpgrade{Supported: true}), "ami %s", ami.ID)
		}
		Expect(snapshotAPI.Calls).To(HaveLen(2))
		var values []string
		for _, call := range snapshotAPI.Calls {
			Expect(call.SnapshotIds).To(BeEmpty())
			Expect(call.Filters).To(HaveLen(1))
			Expect(aws.ToString(call.Filters[0].Name)).To(Equal("snapshot-id"))
			Expect(len(call.Filters[0].Values)).To(BeNumerically("<=", 200))
			values = append(values, call.Filters[0].Values...)
		}
		Expect(values).To(HaveLen(201))
	})
	It("should read every page of the snapshot check", func() {
		snapshotAPI.PageSize = 1
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(snapshotAPI.CallCount()).To(Equal(2))
	})
	It("should report Unknown, naming the permission, and retry when DescribeSnapshots is denied", func() {
		snapshotAPI.Denied = true
		ExpectApplied(ctx, env.Client, nodeClass)
		result := ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(result.RequeueAfter).To(BeNumerically("<=", time.Minute))
		denied := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "not authorized to call ec2:DescribeSnapshots"}
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(denied))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(denied))
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(snapshotAPI.Calls).To(HaveLen(2))
	})
	It("should report a denied DescribeSnapshots as ChecksIncomplete after the grace period", func() {
		snapshotAPI.Denied = true
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		awsEnv.Clock.Step(nodeclass.InPlaceUpgradeUnknownGracePeriod)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		incomplete := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonChecksIncomplete, Message: "not authorized to call ec2:DescribeSnapshots"}
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(incomplete))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(incomplete))
	})

	Context("with the EC2NodeClass controller", func() {
		var nodeClassController *nodeclass.Controller

		BeforeEach(func() {
			nodeClassController = newController()
			nodeClass.Spec.Tags = map[string]string{"team": "a"}
			ExpectApplied(ctx, env.Client, nodeClass)
		})

		for _, gate := range []struct {
			name                            string
			replaceRootVolume, inPlaceDrift bool
		}{
			{"ReplaceRootVolume AWS feature gate", false, true},
			{"InPlaceDrift feature gate", true, false},
		} {
			Context(gate.name+" disabled", func() {
				var recorder *record.FakeRecorder
				// inactiveEvents drains the events the real recorder let through, which dedupes them.
				inactiveEvents := func() []string {
					var out []string
					for {
						select {
						case e := <-recorder.Events:
							if strings.Contains(e, "InPlaceUpgradeInactive") {
								out = append(out, e)
							}
						default:
							return out
						}
					}
				}
				BeforeEach(func() {
					ctx = withGates(ctx, gate.replaceRootVolume, gate.inPlaceDrift)
					recorder = record.NewFakeRecorder(100)
					nodeClassController = nodeclass.NewController(awsEnv.Clock, env.Client, cloudProvider, events.NewRecorder(recorder), fake.DefaultRegion,
						awsEnv.SubnetProvider, awsEnv.SecurityGroupProvider, awsEnv.AMIProvider, awsEnv.InstanceProfileProvider, awsEnv.InstanceTypesProvider,
						awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.EC2API, awsEnv.ValidationCache,
						awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
				})
				It("should make no in-place EC2 calls and write no inPlaceUpgrade", func() {
					ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					Expect(nodeClass.Status.AMIs).To(HaveLen(2))
					for _, ami := range nodeClass.Status.AMIs {
						Expect(ami.InPlaceUpgrade).To(BeNil())
					}
					Expect(snapshotAPI.CallCount()).To(Equal(0))
					Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
					Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
				})
				It("should clear inPlaceUpgrade written while the gate was enabled", func() {
					gateOn := withGates(ctx, true, true)
					ExpectObjectReconciled(gateOn, env.Client, nodeClassController, nodeClass)
					Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
					ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
					Expect(inPlaceUpgrade("ami-amd64")).To(BeNil())
					Expect(inPlaceUpgrade("ami-arm64")).To(BeNil())
				})
				It("should warn once that ReplaceRootVolume is inactive", func() {
					ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
					ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
					warnings := inactiveEvents()
					Expect(warnings).To(HaveLen(1))
					Expect(warnings[0]).To(HavePrefix(corev1.EventTypeWarning))
					Expect(warnings[0]).To(ContainSubstring("ReplaceRootVolume AWS feature gate"))
					Expect(warnings[0]).To(ContainSubstring("InPlaceDrift feature gate"))
				})
				It("should not warn for an EC2NodeClass with amiDriftAction ReplaceNode", func() {
					nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
					ExpectApplied(ctx, env.Client, nodeClass)
					ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
					Expect(inactiveEvents()).To(BeEmpty())
				})
			})
		}
		It("should mark AMIs supported without a CreateReplaceRootVolumeTask call or a real describe", func() {
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.ForEach(func(input *ec2.DescribeReplaceRootVolumeTasksInput) {
				Expect(aws.ToBool(input.DryRun)).To(BeTrue())
			})
		})
	})

	Context("InPlaceUpgradeAuthorized", func() {
		var nodeClassController *nodeclass.Controller

		authorized := func() *status.Condition {
			GinkgoHelper()
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			return nodeClass.StatusConditions().Get(v1.ConditionTypeInPlaceUpgradeAuthorized)
		}
		expectFalse := func(reason, message string) {
			GinkgoHelper()
			c := authorized()
			Expect(c).ToNot(BeNil())
			Expect(c.IsFalse()).To(BeTrue(), "expected False, got %s", c.Status)
			Expect(c.Reason).To(Equal(reason))
			Expect(c.Message).To(Equal(message))
		}
		dryRuns := func() []*ec2.DescribeReplaceRootVolumeTasksInput {
			var out []*ec2.DescribeReplaceRootVolumeTasksInput
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.ForEach(func(input *ec2.DescribeReplaceRootVolumeTasksInput) {
				out = append(out, input)
			})
			return out
		}

		BeforeEach(func() {
			nodeClassController = newController()
			ExpectApplied(ctx, env.Client, nodeClass)
		})
		It("should be True after one unfiltered DescribeReplaceRootVolumeTasks dry run per cache period, and not part of Ready", func() {
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
			Expect(nodeClass.StatusConditions().IsDependentCondition(v1.ConditionTypeInPlaceUpgradeAuthorized)).To(BeFalse())
			Expect(dryRuns()).To(HaveLen(1))
			Expect(aws.ToBool(dryRuns()[0].DryRun)).To(BeTrue())
			Expect(dryRuns()[0].Filters).To(BeEmpty())
			// Another ReplaceRootVolume EC2NodeClass shares the result.
			other := test.EC2NodeClass(v1.EC2NodeClass{Spec: *nodeClass.Spec.DeepCopy()})
			ExpectApplied(ctx, env.Client, other)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, other)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(dryRuns()).To(HaveLen(1))
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(dryRuns()).To(HaveLen(2))
		})
		It("should be False when the dry run is denied, keeping the EC2NodeClass Ready and its AMIs supported", func() {
			awsEnv.EC2API.DenyDescribeReplaceRootVolumeTasks(true)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			expectFalse("DescribeReplaceRootVolumeTasksUnauthorized", "Controller isn't authorized to call ec2:DescribeReplaceRootVolumeTasks")
			Expect(nodeClass.StatusConditions().Root().IsTrue()).To(BeTrue())
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			// The cached denial holds for the cache period even once the role is fixed.
			awsEnv.EC2API.DenyDescribeReplaceRootVolumeTasks(false)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsFalse()).To(BeTrue())
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
		})
		Context("with dry runs disabled", func() {
			BeforeEach(func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{DisableDryRun: lo.ToPtr(true), FeatureGates: test.FeatureGates{ReplaceRootVolume: lo.ToPtr(true)}}))
			})
			It("should be Unknown without calling EC2", func() {
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				c := authorized()
				Expect(c.IsUnknown()).To(BeTrue())
				Expect(c.Reason).To(Equal(nodeclass.ConditionReasonDryRunDisabled))
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			})
		})
		It("should be Unknown and retried, without caching, when the dry run fails transiently", func() {
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded", Message: "Request limit exceeded."}, fake.MaxCalls(1))
			result := ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(result.RequeueAfter).To(BeNumerically("<=", time.Minute))
			c := authorized()
			Expect(c.IsUnknown()).To(BeTrue())
			Expect(c.Reason).To(Equal(nodeclass.ConditionReasonInPlaceUpgradeDryRunFailed))
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
		})
		It("should be cleared when the EC2NodeClass switches to ReplaceNode or the ReplaceRootVolume AWS feature gate is disabled", func() {
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized()).To(BeNil())
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceRootVolume)
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
			gateOff := options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReplaceRootVolume: lo.ToPtr(false)}}))
			ExpectObjectReconciled(gateOff, env.Client, nodeClassController, nodeClass)
			Expect(authorized()).To(BeNil())
		})
	})

	Context("Unknown grace period", func() {
		It("should keep the grace period while the result stays Unknown, across messages and status.amis being rebuilt", func() {
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodeClass)
			// The reconcilers are driven directly, so the in-place reconciler's own AMI List can fail while status.amis
			// is kept.
			amiReconciler := nodeclass.NewAMIReconciler(awsEnv.Clock, awsEnv.AMIProvider)
			reconciler := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API)
			run := func(r reconcile.TypedReconciler[*v1.EC2NodeClass]) *v1.InPlaceUpgrade {
				GinkgoHelper()
				_, err := r.Reconcile(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				ami, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-amd64" })
				Expect(ok).To(BeTrue())
				return ami.InPlaceUpgrade
			}
			run(amiReconciler)
			Expect(run(reconciler)).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
			// A different check fails, so the result stays Unknown with a new message.
			awsEnv.Clock.Step(10 * time.Minute)
			snapshotAPI.Error = nil
			awsEnv.AMICache.Flush()
			awsEnv.EC2API.NextError.Set(fmt.Errorf("throttled"))
			Expect(run(reconciler)).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "describing the AMI failed"}))
			awsEnv.Clock.Step(5*time.Minute - time.Second)
			snapshotAPI.Error = fmt.Errorf("throttled")
			awsEnv.AMICache.Flush()
			run(amiReconciler)
			Expect(run(reconciler)).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
			awsEnv.Clock.Step(time.Second)
			Expect(run(reconciler)).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonChecksIncomplete, Message: "checking the root snapshot's permissions failed"}))
		})
		It("should restart the grace period after a controller restart, and keep ChecksIncomplete across one", func() {
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnknown))
			awsEnv.Clock.Step(nodeclass.InPlaceUpgradeUnknownGracePeriod - time.Minute)
			// A new controller has no record of when the result became Unknown, so its grace period starts now.
			restarted := newController()
			ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
			awsEnv.Clock.Step(nodeclass.InPlaceUpgradeUnknownGracePeriod - time.Minute)
			ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnknown))
			awsEnv.Clock.Step(time.Minute)
			ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
			incomplete := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonChecksIncomplete, Message: "checking the root snapshot's permissions failed"}
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(incomplete))
			// ChecksIncomplete is in status, so another restart keeps it while the checks keep failing.
			ExpectObjectReconciled(ctx, env.Client, newController(), nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(incomplete))
			snapshotAPI.Error = nil
			ExpectObjectReconciled(ctx, env.Client, newController(), nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		})
		It("should start a new grace period once the result has left Unknown", func() {
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			awsEnv.Clock.Step(nodeclass.InPlaceUpgradeUnknownGracePeriod - time.Minute)
			snapshotAPI.Error = nil
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			// Snapshot results are cached, so a failing check needs an uncached snapshot.
			awsEnv.Clock.Step(time.Minute)
			setImages(image("ami-amd64", "x86_64", "snap-amd64-2"), arm64Image)
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnknown))
			awsEnv.Clock.Step(nodeclass.InPlaceUpgradeUnknownGracePeriod - time.Minute)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnknown))
			awsEnv.Clock.Step(time.Minute)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonChecksIncomplete))
		})
	})
})

// listedAMIs is an AMI provider whose List returns amis, which can hold more AMIs than an EC2NodeClass resolves.
type listedAMIs struct {
	amis amifamily.AMIs
}

func (l listedAMIs) List(context.Context, *v1.EC2NodeClass) (amifamily.AMIs, error) {
	return l.amis, nil
}

func (l listedAMIs) Get(context.Context, *v1.EC2NodeClass, string) (amifamily.AMI, error) {
	panic("the in-place upgrade reconciler reads every AMI with List")
}
