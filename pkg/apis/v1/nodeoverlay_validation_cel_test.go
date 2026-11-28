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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/karpenter/pkg/apis/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/labels"
	"sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

var _ = Describe("NodeOverlay CEL/Validation", func() {
	var nodeOverlay *v1alpha1.NodeOverlay
	BeforeEach(func() {
		nodeOverlay = test.NodeOverlay()
	})
	// in returns an In requirement on key with a value the key's known values, if any, accept.
	in := func(key string) v1alpha1.NodeSelectorRequirement {
		value := "test"
		if known, ok := labels.KnownValues(key); ok {
			value = sets.List(known)[0]
		}
		return v1alpha1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{value}}
	}

	It("should allow well known labels that aren't denied on NodeOverlays, including tenancy", func() {
		allowed := labels.WellKnown().Difference(sets.New(labels.Denied(labels.NodeOverlay)...))
		Expect(allowed.Has(v1.LabelInstanceTenancy)).To(BeTrue())
		for label := range allowed {
			overlay := nodeOverlay.DeepCopy()
			overlay.Name = test.RandomName()
			overlay.Spec.Requirements = []v1alpha1.NodeSelectorRequirement{in(label)}
			Expect(env.Client.Create(ctx, overlay)).To(Succeed(), label)
			Expect(overlay.RuntimeValidate(ctx)).To(Succeed(), label)
		}
	})
	It("should deny the reserved capacity and placement group labels", func() {
		Expect(labels.Denied(labels.NodeOverlay)).To(ContainElements(
			v1.LabelCapacityReservationID,
			v1.LabelCapacityReservationType,
			v1.LabelCapacityReservationInterruptible,
			v1.LabelPlacementGroupID,
			v1.LabelPlacementGroupPartition,
		))
		for _, label := range labels.Denied(labels.NodeOverlay) {
			overlay := nodeOverlay.DeepCopy()
			overlay.Name = test.RandomName()
			overlay.Spec.Requirements = []v1alpha1.NodeSelectorRequirement{in(label)}
			message := fmt.Sprintf("label %q is restricted on NodeOverlay", label)
			Expect(env.Client.Create(ctx, overlay)).To(MatchError(ContainSubstring(message)), label)
			Expect(overlay.RuntimeValidate(ctx)).To(MatchError(ContainSubstring(message)), label)
		}
	})
	// NodeOverlays have no owner, so every co-installed binary validates every one. An overlay that requires EKS's
	// labels matches none of this binary's instance types, so it's accepted and doesn't apply here.
	It("should accept eks.amazonaws.com keys", func() {
		nodeOverlay.Spec.Requirements = []v1alpha1.NodeSelectorRequirement{in("eks.amazonaws.com/compute-type")}
		Expect(env.Client.Create(ctx, nodeOverlay)).To(Succeed())
		Expect(nodeOverlay.RuntimeValidate(ctx)).To(Succeed())
	})
})
