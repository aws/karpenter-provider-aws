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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/object"
	"github.com/samber/lo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/nodeclass"
	"github.com/aws/karpenter-provider-aws/pkg/fake"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

const deniedMessage = "User is not authorized to perform this operation because no identity-based policy allows it"

var _ = Describe("NodeClass Root Volume Replacement Authorization", func() {
	var instanceID string
	expectInPlaceUpgrades := func(expected *v1.InPlaceUpgrade) {
		GinkgoHelper()
		Expect(nodeClass.Status.AMIs).ToNot(BeEmpty())
		for _, ami := range nodeClass.Status.AMIs {
			Expect(ami.InPlaceUpgrade).To(Equal(expected), ami.ID)
		}
	}
	BeforeEach(func() {
		nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceRootVolume)
		nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Tags: map[string]string{"*": "*"}}}
		nodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
		awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{Images: []ec2types.Image{{
			Name:           aws.String("amd64"),
			ImageId:        aws.String("ami-amd64"),
			CreationDate:   aws.String(time.Now().Format(time.RFC3339)),
			Architecture:   ec2types.ArchitectureValuesX8664,
			RootDeviceName: aws.String("/dev/xvda"),
			BlockDeviceMappings: []ec2types.BlockDeviceMapping{{
				DeviceName: aws.String("/dev/xvda"),
				Ebs:        &ec2types.EbsBlockDevice{SnapshotId: aws.String("snap-amd64")},
			}},
			Tags:  []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("amd64")}},
			State: ec2types.ImageStateAvailable,
		}}})
		instanceID = fake.InstanceID()
		awsEnv.EC2API.Instances.Store(instanceID, ec2types.Instance{
			InstanceId: aws.String(instanceID),
			State:      &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
		})
		nodeClaim := coretest.NodeClaim(karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{karpv1.NodePoolLabelKey: "default"}},
			Spec: karpv1.NodeClaimSpec{
				NodeClassRef: &karpv1.NodeClassReference{
					Group: object.GVK(nodeClass).Group,
					Kind:  object.GVK(nodeClass).Kind,
					Name:  nodeClass.Name,
				},
			},
			Status: karpv1.NodeClaimStatus{ProviderID: fake.ProviderID(instanceID)},
		})
		ExpectApplied(ctx, env.Client, nodeClaim)
	})
	It("should support in-place upgrades to every AMI when every dry run succeeds", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		expectInPlaceUpgrades(&v1.InPlaceUpgrade{Supported: true})

		Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(len(nodeClass.Status.AMIs)))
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
		Expect(lo.FromPtr(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Pop().DryRun)).To(BeTrue())
		Expect(lo.FromPtr(awsEnv.EC2API.DescribeSnapshotsBehavior.CalledWithInput.Pop().DryRun)).To(BeTrue())
	})
	DescribeTable("should mark every AMI unauthorized with a message naming the denied call, without blocking launches",
		func(setupFn func(), expectedMessage string) {
			ExpectApplied(ctx, env.Client, nodeClass)
			setupFn()
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			expectInPlaceUpgrades(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: expectedMessage})
			Expect(nodeClass.StatusConditions().Root().IsTrue()).To(BeTrue())

			// The denial is cached, so it holds even once the call would succeed.
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Reset()
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Reset()
			awsEnv.EC2API.DescribeSnapshotsBehavior.Error.Reset()
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			expectInPlaceUpgrades(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: expectedMessage})

			awsEnv.ValidationCache.Flush()
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			expectInPlaceUpgrades(&v1.InPlaceUpgrade{Supported: true})
		},
		Entry("CreateReplaceRootVolumeTask", func() {
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"}, fake.MaxCalls(0))
		}, "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask: "+deniedMessage),
		Entry("DescribeReplaceRootVolumeTasks", func() {
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"}, fake.MaxCalls(0))
		}, "Controller isn't authorized to call ec2:DescribeReplaceRootVolumeTasks: "+deniedMessage),
		Entry("DescribeSnapshots", func() {
			awsEnv.EC2API.DescribeSnapshotsBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"}, fake.MaxCalls(0))
		}, "Controller isn't authorized to call ec2:DescribeSnapshots: "+deniedMessage),
	)
	It("should name the tagging permissions when CreateReplaceRootVolumeTask is only denied with the task tags", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		// Only the first dry run, which carries the task tags, is denied.
		awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"}, fake.MaxCalls(1))
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.Status.AMIs[0].InPlaceUpgrade).To(Equal(&v1.InPlaceUpgrade{
			Reason: v1.InPlaceUpgradeReasonUnauthorized,
			Message: "Controller isn't authorized to tag the replace-root-volume-task it creates (ec2:CreateTags with " +
				"ec2:CreateAction=CreateReplaceRootVolumeTask, and ec2:CreateReplaceRootVolumeTask on replace-root-volume-task/* " +
				"with the cluster's request tags): " + deniedMessage,
		}))
	})
	It("should keep AMIs that fail an AMI-level check unsupported for that check", func() {
		awsEnv.EC2API.DescribeSnapshotsBehavior.Output.Set(&ec2.DescribeSnapshotsOutput{})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		expectInPlaceUpgrades(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable})
	})
	It("should keep the AMI-level results without dry runs until the EC2NodeClass has a running instance", func() {
		awsEnv.EC2API.Instances.Store(instanceID, ec2types.Instance{
			InstanceId: aws.String(instanceID),
			State:      &ec2types.InstanceState{Name: ec2types.InstanceStateNamePending},
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		expectInPlaceUpgrades(&v1.InPlaceUpgrade{Supported: true})
		Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
		Expect(nodeClass.StatusConditions().Root().IsTrue()).To(BeTrue())
	})
	It("should not dry run when amiDriftPolicy isn't ReplaceRootVolume", func() {
		nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceInstance)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		expectInPlaceUpgrades(nil)
		Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
	})
	It("should keep the AMI-level results without dry runs when dry runs are disabled", func() {
		nodeClass.Status.AMIs = []v1.AMI{{ID: "ami-1", InPlaceUpgrade: &v1.InPlaceUpgrade{Supported: true}}}
		reconciler := nodeclass.NewRootVolumeReplacementAuthorizationReconciler(env.Client, cloudProvider, awsEnv.EC2API, awsEnv.ValidationCache, true)
		_, err := reconciler.Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		expectInPlaceUpgrades(&v1.InPlaceUpgrade{Supported: true})
		Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
	})
})
