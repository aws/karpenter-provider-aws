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
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/object"
	opstatus "github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/aws/karpenter-provider-aws/pkg/test"
	"github.com/aws/karpenter-provider-aws/pkg/test/registration"
	"github.com/aws/karpenter-provider-aws/pkg/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Tag keys", func() {
	It("should read the NodePool back from the tag it was launched with when the tag key differs from the label key", func() {
		tagKeys := registration.CurrentTagKeys()
		tagKeys.NodePool = "example.com/nodepool"
		registration.SetTagKeys(GinkgoTB(), tagKeys)

		nodeClass := test.EC2NodeClass()
		nodeClass.StatusConditions().SetTrue(opstatus.ConditionReady)
		nodeClassRef := &karpv1.NodeClassReference{Group: object.GVK(nodeClass).Group, Kind: object.GVK(nodeClass).Kind, Name: nodeClass.Name}
		nodePool := coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{NodeClassRef: nodeClassRef}}}})
		nodeClaim := coretest.NodeClaim(karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name}},
			Spec:       karpv1.NodeClaimSpec{NodeClassRef: nodeClassRef},
		})
		ExpectApplied(ctx, env.Client, nodeClass, nodePool, nodeClaim)
		_, err := awsEnv.SubnetProvider.List(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())

		created, err := cloudProvider.Create(ctx, nodeClaim)
		Expect(err).ToNot(HaveOccurred())
		// The fake CreateFleet doesn't keep the request's tags on the instances it launches, so copy the instance
		// tags Create sent onto the instance before reading it back.
		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
		tagSpec, ok := lo.Find(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop().TagSpecifications, func(t ec2types.TagSpecification) bool {
			return t.ResourceType == ec2types.ResourceTypeInstance
		})
		Expect(ok).To(BeTrue())
		id, err := utils.ParseInstanceID(created.Status.ProviderID)
		Expect(err).ToNot(HaveOccurred())
		stored, ok := awsEnv.EC2API.Instances.Load(id)
		Expect(ok).To(BeTrue())
		instance := stored.(ec2types.Instance)
		instance.Tags = tagSpec.Tags
		awsEnv.EC2API.Instances.Store(id, instance)

		got, err := cloudProvider.Get(ctx, created.Status.ProviderID)
		Expect(err).ToNot(HaveOccurred())
		Expect(got.Labels).To(HaveKeyWithValue(karpv1.NodePoolLabelKey, nodePool.Name))
		// Get resolves the instance type through the NodePool it finds by the tag, and leaves it out if it doesn't.
		Expect(got.Labels).To(HaveKey(corev1.LabelInstanceTypeStable))
	})
})
