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

package v1_test

import (
	"fmt"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/labels"
	"sigs.k8s.io/karpenter/pkg/test"
)

var _ = Describe("CEL/Validation", func() {
	var nodePool *karpv1.NodePool

	BeforeEach(func() {
		nodePool = &karpv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: test.RandomName()},
			Spec: karpv1.NodePoolSpec{
				Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Group: "karpenter.k8s.aws",
							Kind:  "EC2NodeClass",
							Name:  "default",
						},
						Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
							{
								Key:      karpv1.CapacityTypeLabelKey,
								Operator: corev1.NodeSelectorOpExists,
							},
						},
					},
				},
			},
		}
	})
	Context("Requirements", func() {
		It("should allow well known label exceptions", func() {
			oldNodePool := nodePool.DeepCopy()
			// Keys with known values reject "test" at runtime; they're covered below.
			for label := range labels.WellKnown().Difference(sets.New(labels.Denied(labels.NodePool)...)) {
				if _, ok := labels.KnownValues(label); ok {
					continue
				}
				nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
					{Key: label, Operator: corev1.NodeSelectorOpIn, Values: []string{"test"}},
				}
				Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
				Expect(nodePool.RuntimeValidate(ctx)).To(Succeed())
				Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
				nodePool = oldNodePool.DeepCopy()
			}
		})
		It("should fail validation with only invalid capacity types", func() {
			oldNodePool := nodePool.DeepCopy()
			test.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"xspot"}, // Invalid value
			})
			Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
			Expect(nodePool.RuntimeValidate(ctx)).ToNot(Succeed())
			Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
			nodePool = oldNodePool.DeepCopy()
		})
		It("should pass validation with valid capacity types", func() {
			oldNodePool := nodePool.DeepCopy()
			test.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{karpv1.CapacityTypeOnDemand}, // Valid value
			})
			Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
			Expect(nodePool.RuntimeValidate(ctx)).To(Succeed())
			Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
			nodePool = oldNodePool.DeepCopy()
		})
		It("should fail open if invalid and valid capacity types are present", func() {
			oldNodePool := nodePool.DeepCopy()
			test.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{karpv1.CapacityTypeOnDemand, "xspot"}, // Valid and invalid value
			})
			Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
			Expect(nodePool.RuntimeValidate(ctx)).To(Succeed())
			Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
			nodePool = oldNodePool.DeepCopy()
		})

		It("should fail validation with only invalid tenancy types", func() {
			oldNodePool := nodePool.DeepCopy()
			test.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      v1.LabelInstanceTenancy,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{"xdedicated"}, // Invalid value
			})
			Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
			Expect(nodePool.RuntimeValidate(ctx)).ToNot(Succeed())
			Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
			nodePool = oldNodePool.DeepCopy()
		})
		It("should pass validation with valid tenancy types", func() {
			oldNodePool := nodePool.DeepCopy()
			test.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      v1.LabelInstanceTenancy,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{string(ec2types.TenancyDefault)}, // Valid value
			})
			Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
			Expect(nodePool.RuntimeValidate(ctx)).To(Succeed())
			Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
			nodePool = oldNodePool.DeepCopy()
		})
		It("should fail open if invalid and valid tenancy types are present", func() {
			oldNodePool := nodePool.DeepCopy()
			test.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{
				Key:      v1.LabelInstanceTenancy,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{string(ec2types.TenancyDefault), "xdedicated"}, // Valid and invalid value
			})
			Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
			Expect(nodePool.RuntimeValidate(ctx)).To(Succeed())
			Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
			nodePool = oldNodePool.DeepCopy()
		})
		It("should deny keys denied on NodePools, including the EC2NodeClass label", func() {
			Expect(labels.Denied(labels.NodePool)).To(ContainElement(v1.LabelNodeClass))
			for _, label := range labels.Denied(labels.NodePool) {
				np := nodePool.DeepCopy()
				np.Name = test.RandomName()
				test.ReplaceRequirements(np, karpv1.NodeSelectorRequirementWithMinValues{Key: label, Operator: corev1.NodeSelectorOpExists})
				message := fmt.Sprintf("label %q is restricted on NodePool", label)
				Expect(env.Client.Create(ctx, np)).To(MatchError(ContainSubstring(message)), label)
				Expect(np.RuntimeValidate(ctx)).To(MatchError(ContainSubstring(message)), label)
			}
		})
		// OSS Karpenter can share these CRDs with EKS Auto Mode, so admission leaves eks.amazonaws.com open for EKS's
		// NodePools, while this binary rejects it on the NodePools it owns. The rule depends only on the key, not the
		// operator, so one operator with values and one without are enough.
		DescribeTable("should admit eks.amazonaws.com keys and reject them at runtime",
			func(operator corev1.NodeSelectorOperator, values ...string) {
				test.ReplaceRequirements(nodePool, karpv1.NodeSelectorRequirementWithMinValues{Key: "eks.amazonaws.com/compute-type", Operator: operator, Values: values})
				Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
				Expect(nodePool.RuntimeValidate(ctx)).To(MatchError(ContainSubstring(`label domain "eks.amazonaws.com" is restricted`)))
			},
			Entry("In", corev1.NodeSelectorOpIn, "auto"),
			Entry("DoesNotExist", corev1.NodeSelectorOpDoesNotExist),
		)
	})
	Context("Labels", func() {
		It("should allow well known label exceptions", func() {
			oldNodePool := nodePool.DeepCopy()
			for label := range labels.WellKnown().Difference(sets.New(labels.Denied(labels.NodePool)...)) {
				nodePool.Spec.Template.Labels = map[string]string{
					label: "test",
				}
				Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
				Expect(nodePool.RuntimeValidate(ctx)).To(Succeed())
				Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
				nodePool = oldNodePool.DeepCopy()
			}
		})
		It("should deny keys denied on NodePools, including the EC2NodeClass label", func() {
			Expect(labels.Denied(labels.NodePool)).To(ContainElement(v1.LabelNodeClass))
			for _, label := range labels.Denied(labels.NodePool) {
				np := nodePool.DeepCopy()
				np.Name = test.RandomName()
				np.Spec.Template.Labels = map[string]string{label: "test"}
				message := fmt.Sprintf("label %q is restricted on NodePool", label)
				Expect(env.Client.Create(ctx, np)).To(MatchError(ContainSubstring(message)), label)
				Expect(np.RuntimeValidate(ctx)).To(MatchError(ContainSubstring(message)), label)
			}
		})
		It("should admit eks.amazonaws.com labels and reject them at runtime", func() {
			nodePool.Spec.Template.Labels = map[string]string{"eks.amazonaws.com/compute-type": "auto"}
			Expect(env.Client.Create(ctx, nodePool)).To(Succeed())
			Expect(nodePool.RuntimeValidate(ctx)).To(MatchError(ContainSubstring(`label domain "eks.amazonaws.com" is restricted`)))
		})
	})
})
