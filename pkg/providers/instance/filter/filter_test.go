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

package filter_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/awslabs/operatorpkg/option"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/labels/labelstest"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance/filter"
	"github.com/aws/karpenter-provider-aws/pkg/test/registration"
)

var ctx context.Context

// extendedSlots is an arbitrary extended resource used to exercise offering CapacityOverrides.
var extendedSlots = corev1.ResourceName("test.com/extended-slots")

func TestAWS(t *testing.T) {
	ctx = TestContextWithLogger(t)
	// Some container bodies build requirements, which read the label registry, while the spec tree is built.
	labelstest.Register(t, v1.LabelOptions()...)
	RegisterFailHandler(Fail)
	RunSpecs(t, "FilterTest")
}

var _ = Describe("InstanceFiltersTest", func() {
	Context("CompatibleLaunchableFilter", func() {
		It("should filter compatible instances (by requirements)", func() {
			f := filter.CompatibleLaunchableFilter(scheduling.NewRequirements(scheduling.NewRequirement(
				corev1.LabelTopologyZone,
				corev1.NodeSelectorOpIn,
				"zone-1a",
			)), corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1000m"),
			})
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType(
					"compatible-instance",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("2000m")),
					withOfferings(makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a"))),
				),
				makeInstanceType(
					"incompatible-instance",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1b")),
					withResource(corev1.ResourceCPU, resource.MustParse("2000m")),
					withOfferings(makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1b"))),
				),
			})
			expectInstanceTypes(kept, "compatible-instance")
			expectInstanceTypes(rejected, "incompatible-instance")
		})
		It("should filter compatible instances (by requests)", func() {
			f := filter.CompatibleLaunchableFilter(scheduling.NewRequirements(scheduling.NewRequirement(
				corev1.LabelTopologyZone,
				corev1.NodeSelectorOpIn,
				"zone-1a",
			)), corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1000m"),
			})
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType(
					"compatible-instance",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("2000m")),
					withOfferings(makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a"))),
				),
				makeInstanceType(
					"incompatible-instance",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("500m")),
					withOfferings(makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a"))),
				),
			})
			expectInstanceTypes(kept, "compatible-instance")
			expectInstanceTypes(rejected, "incompatible-instance")
		})
		It("should filter available instances", func() {
			f := filter.CompatibleLaunchableFilter(scheduling.NewRequirements(scheduling.NewRequirement(
				corev1.LabelTopologyZone,
				corev1.NodeSelectorOpIn,
				"zone-1a",
			)), corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1000m"),
			})
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType(
					"available-instance",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("2000m")),
					withOfferings(
						makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a")),
					),
				),
				makeInstanceType(
					"unavailable-instance",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("2000m")),
					withOfferings(
						makeOffering(karpv1.CapacityTypeOnDemand, false, withZone("zone-1a")),
					),
				),
			})
			expectInstanceTypes(kept, "available-instance")
			expectInstanceTypes(rejected, "unavailable-instance")
		})
		It("should reject an instance type whose only compatible offering is a full reservation (launchable, not just available)", func() {
			f := filter.CompatibleLaunchableFilter(scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a"),
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeReserved),
			), corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1000m"),
			})
			// Available=true but ReservationCapacity=0 -> not launchable. Pre-decoupling this was Available=false and the
			// filter rejected it; now it must still be rejected via the launchable gate, else a reserved-only NodeClaim
			// falls through and launches on-demand.
			fullReservation := makeOffering(karpv1.CapacityTypeReserved, true, withZone("zone-1a"), withReservationID("cr-full"))
			fullReservation.ReservationCapacity = 0
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType(
					"full-reservation",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("2000m")),
					withOfferings(fullReservation),
				),
				makeInstanceType(
					"launchable-reservation",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("2000m")),
					withOfferings(makeOffering(karpv1.CapacityTypeReserved, true, withZone("zone-1a"), withReservationID("cr-ok"), withReservationCapacity(5))),
				),
			})
			expectInstanceTypes(kept, "launchable-reservation")
			expectInstanceTypes(rejected, "full-reservation")
		})
		// CapacityOverride tests: offerings carry a CapacityOverride that adds/replaces resources.
		// The filter must use AllocatableOfferingsList() so that within-group fit+availability is checked
		// correctly, mirroring the scheduler's fits() logic.
		//
		// These four cases all share the same shape: a zone requirement + CPU/extended-slots requests,
		// one instance type with a base offering and one override offering, expect kept/rejected.
		DescribeTable("CapacityOverride offering groups",
			func(baseAvailable, overrideAvailable bool, overrideZone string, overrideSlots string, expectKept bool) {
				f := filter.CompatibleLaunchableFilter(scheduling.NewRequirements(scheduling.NewRequirement(
					corev1.LabelTopologyZone,
					corev1.NodeSelectorOpIn,
					"zone-1a",
				)), corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2000m"),
					extendedSlots:      resource.MustParse("1"),
				})
				kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
					makeInstanceType("it",
						withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
						withResource(corev1.ResourceCPU, resource.MustParse("4000m")),
						withOfferings(
							makeOffering(karpv1.CapacityTypeOnDemand, baseAvailable, withZone("zone-1a")),
							makeOffering(karpv1.CapacityTypeOnDemand, overrideAvailable, withZone(overrideZone),
								withCapacityOverride(corev1.ResourceList{extendedSlots: resource.MustParse(overrideSlots)})),
						)),
				})
				if expectKept {
					expectInstanceTypes(kept, "it")
					Expect(rejected).To(BeEmpty())
				} else {
					expectInstanceTypes(rejected, "it")
					Expect(kept).To(BeEmpty())
				}
			},
			Entry("override group satisfies request", true, true, "zone-1a", "4", true),
			Entry("override group unavailable", true, false, "zone-1a", "4", false),
			Entry("override group incompatible zone", true, true, "zone-1b", "4", false),
			Entry("base unavailable, override valid", false, true, "zone-1a", "4", true),
		)
		It("should keep an instance type satisfying requests via the base group even when override offerings also exist", func() {
			f := filter.CompatibleLaunchableFilter(scheduling.NewRequirements(scheduling.NewRequirement(
				corev1.LabelTopologyZone,
				corev1.NodeSelectorOpIn,
				"zone-1a",
			)), corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1000m"),
			})
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType(
					"base-fits-instance",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("4000m")),
					withOfferings(
						// Base offering satisfies the request.
						makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a")),
						// Override offering also present but irrelevant — base group already satisfies.
						makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a"),
							withCapacityOverride(corev1.ResourceList{extendedSlots: resource.MustParse("4")}),
						),
					),
				),
			})
			expectInstanceTypes(kept, "base-fits-instance")
			Expect(rejected).To(BeEmpty())
		})
		It("should keep an instance type when only the second of multiple override groups satisfies requests", func() {
			// Three allocatable groups: base (no extended slots), override-A (2 slots — not enough),
			// override-B (8 slots — satisfies the request of 4). Validates the loop iterates past a
			// non-fitting override group before finding one that does fit.
			f := filter.CompatibleLaunchableFilter(scheduling.NewRequirements(scheduling.NewRequirement(
				corev1.LabelTopologyZone,
				corev1.NodeSelectorOpIn,
				"zone-1a",
			)), corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("2000m"),
				extendedSlots:      resource.MustParse("4"),
			})
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType(
					"multi-override-instance",
					withRequirements(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "zone-1a")),
					withResource(corev1.ResourceCPU, resource.MustParse("4000m")),
					withOfferings(
						// Base offering: available + compatible, but no extended slots — doesn't fit.
						makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a")),
						// Override-A: fits CPU, but only 2 extended slots — doesn't satisfy 4.
						makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a"),
							withCapacityOverride(corev1.ResourceList{extendedSlots: resource.MustParse("2")}),
						),
						// Override-B: available + compatible + 8 extended slots — satisfies request.
						makeOffering(karpv1.CapacityTypeOnDemand, true, withZone("zone-1a"),
							withCapacityOverride(corev1.ResourceList{extendedSlots: resource.MustParse("8")}),
						),
					),
				),
			})
			expectInstanceTypes(kept, "multi-override-instance")
			Expect(rejected).To(BeEmpty())
		})
	})

	Context("CapacityReservationTypeFilter", func() {
		DescribeTable(
			"should prioritize the capacity reservation type with the cheapest offering",
			func(selectedType v1.CapacityReservationType, selectedInterruptible bool) {
				f := filter.CapacityReservationTypeFilter(scheduling.NewRequirements(
					scheduling.NewRequirement(
						karpv1.CapacityTypeLabelKey,
						corev1.NodeSelectorOpIn,
						karpv1.CapacityTypeReserved,
					),
					scheduling.NewRequirement(
						corev1.LabelTopologyZone,
						corev1.NodeSelectorOpIn,
						"zone-1a",
					),
				))

				keptInstanceTypes := []*cloudprovider.InstanceType{
					makeInstanceType(fmt.Sprintf("cheap-instance-%s-%t", string(selectedType), selectedInterruptible), withOfferings(
						makeOffering(karpv1.CapacityTypeReserved, true, withCapacityReservationType(selectedType), withPrice(5.0), withZone("zone-1a"), withInterruptible(selectedInterruptible)),
					)),
					makeInstanceType(fmt.Sprintf("expensive-instance-%s-%t", string(selectedType), selectedInterruptible), withOfferings(
						makeOffering(karpv1.CapacityTypeReserved, true, withCapacityReservationType(selectedType), withPrice(10.0), withZone("zone-1a"), withInterruptible(selectedInterruptible)),
					)),
				}
				rejectedInstanceTypes := lo.FlatMap(
					v1.CapacityReservationType("").Values(),
					func(t v1.CapacityReservationType, _ int) []*cloudprovider.InstanceType {
						var instances []*cloudprovider.InstanceType
						for _, interruptible := range []bool{false, true} {
							// Capacity blocks can't be interruptible
							if t == v1.CapacityReservationTypeCapacityBlock && interruptible {
								continue
							}
							if t == selectedType && interruptible == selectedInterruptible {
								continue
							}
							instances = append(instances, makeInstanceType(
								fmt.Sprintf("expensive-instance-%s-%t", string(t), interruptible),
								withOfferings(
									makeOffering(karpv1.CapacityTypeReserved, true, withCapacityReservationType(t), withPrice(10.0), withZone("zone-1a"), withInterruptible(interruptible)),
									// Include offerings which are cheaper than the cheapest selected offering, but are unavailable and incompatible
									// respectively to ensure compatible and available offering checks are performed correctly.
									makeOffering(karpv1.CapacityTypeReserved, false, withCapacityReservationType(t), withPrice(1.0), withZone("zone-1a"), withInterruptible(interruptible)),
									makeOffering(karpv1.CapacityTypeReserved, true, withCapacityReservationType(t), withPrice(1.0), withZone("zone-1b"), withInterruptible(interruptible)),
								),
							))
						}
						return instances
					},
				)

				kept, rejected := f.FilterReject(lo.Flatten([][]*cloudprovider.InstanceType{keptInstanceTypes, rejectedInstanceTypes}))
				expectInstanceTypes(kept, lo.Map(keptInstanceTypes, func(it *cloudprovider.InstanceType, _ int) string { return it.Name })...)
				expectInstanceTypes(rejected, lo.Map(rejectedInstanceTypes, func(it *cloudprovider.InstanceType, _ int) string { return it.Name })...)
			},
			Entry("when the type is default", v1.CapacityReservationTypeDefault, false),
			Entry("when the type is capacity-block", v1.CapacityReservationTypeCapacityBlock, false),
			Entry("when the type is default interruptible", v1.CapacityReservationTypeDefault, true),
		)
		DescribeTable(
			"should break ties by priority",
			func(selectedType v1.CapacityReservationType, selectedInterruptible bool, rejectedType v1.CapacityReservationType, rejectedInterruptible bool) {
				f := filter.CapacityReservationTypeFilter(scheduling.NewRequirements(scheduling.NewRequirement(
					karpv1.CapacityTypeLabelKey,
					corev1.NodeSelectorOpIn,
					karpv1.CapacityTypeReserved,
				)))
				selectedName := fmt.Sprintf("%s-%t", string(selectedType), selectedInterruptible)
				rejectedName := fmt.Sprintf("%s-%t", string(rejectedType), rejectedInterruptible)
				kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
					makeInstanceType(selectedName, withOfferings(
						makeOffering(karpv1.CapacityTypeReserved, true, withPrice(5.0), withCapacityReservationType(selectedType), withInterruptible(selectedInterruptible)),
					)),
					makeInstanceType(rejectedName, withOfferings(
						makeOffering(karpv1.CapacityTypeReserved, true, withPrice(5.0), withCapacityReservationType(rejectedType), withInterruptible(rejectedInterruptible)),
					)),
				})
				expectInstanceTypes(kept, selectedName)
				expectInstanceTypes(rejected, rejectedName)
			},
			Entry("when the two capacity reservations are default and capacity-block", v1.CapacityReservationTypeDefault, false, v1.CapacityReservationTypeCapacityBlock, false),
			Entry("when the two capacity reservations are capacity-block and interruptible default", v1.CapacityReservationTypeCapacityBlock, false, v1.CapacityReservationTypeDefault, true),
			Entry("when the two capacity reservations are default and interruptible default", v1.CapacityReservationTypeDefault, false, v1.CapacityReservationTypeDefault, true),
		)
		DescribeTable(
			"should remove offerings which aren't the selected capacity reservation type",
			func(selectedType v1.CapacityReservationType, selectedInterruptible bool) {
				f := filter.CapacityReservationTypeFilter(scheduling.NewRequirements(scheduling.NewRequirement(
					karpv1.CapacityTypeLabelKey,
					corev1.NodeSelectorOpIn,
					karpv1.CapacityTypeReserved,
				)))
				kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
					makeInstanceType("pin-instance", withOfferings(
						makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.0), withCapacityReservationType(selectedType), withInterruptible(selectedInterruptible)),
					)),
					makeInstanceType("filter-instance", withOfferings(lo.FlatMap(
						v1.CapacityReservationType("").Values(),
						func(t v1.CapacityReservationType, _ int) []*cloudprovider.Offering {
							var offerings []*cloudprovider.Offering
							for _, interruptible := range []bool{false, true} {
								// Capacity blocks can't be interruptible
								if t == v1.CapacityReservationTypeCapacityBlock && interruptible {
									continue
								}
								offerings = append(offerings, makeOffering(
									karpv1.CapacityTypeReserved,
									true,
									withPrice(5.0),
									withCapacityReservationType(t),
									withInterruptible(interruptible),
								))
							}
							return offerings
						},
					)...)),
				})
				expectInstanceTypes(kept, "pin-instance", "filter-instance")
				Expect(rejected).To(BeEmpty())
				for _, it := range kept {
					Expect(it.Offerings).To(HaveLen(1))
					Expect(it.Offerings[0].CapacityType()).To(Equal(karpv1.CapacityTypeReserved))
					Expect(it.Offerings[0].Requirements.Get(v1.LabelCapacityReservationType).Any()).To(Equal(string(selectedType)))
					Expect(it.Offerings[0].Requirements.Get(v1.LabelCapacityReservationInterruptible).Any()).To(Equal(strconv.FormatBool(selectedInterruptible)))
				}
			},
			Entry("when the type is default", v1.CapacityReservationTypeDefault, false),
			Entry("when the type is default interruptible", v1.CapacityReservationTypeDefault, true),
			Entry("when the type is capacity-block", v1.CapacityReservationTypeCapacityBlock, false),
		)
		It("should not filter instance types when the nodeclaim is not compatible with capacity type reserved", func() {
			f := filter.CapacityReservationTypeFilter(scheduling.NewRequirements(scheduling.NewRequirement(
				karpv1.CapacityTypeLabelKey,
				corev1.NodeSelectorOpNotIn,
				karpv1.CapacityTypeReserved,
			)))
			instanceTypes := lo.Map(v1.CapacityReservationType("").Values(), func(t v1.CapacityReservationType, _ int) *cloudprovider.InstanceType {
				return makeInstanceType(fmt.Sprintf("%s-instance", string(t)), withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.0), withCapacityReservationType(t)),
				))
			})
			kept, rejected := f.FilterReject(instanceTypes)
			expectInstanceTypes(kept, lo.Map(instanceTypes, func(it *cloudprovider.InstanceType, _ int) string { return it.Name })...)
			Expect(rejected).To(BeEmpty())
		})
	})

	Context("CapacityBlockFilter", func() {
		It("should select the instance type with the cheapest capacity-block offering", func() {
			f := filter.CapacityBlockFilter(scheduling.NewRequirements(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpExists)))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("cheap-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock)),
					makeOffering(karpv1.CapacityTypeReserved, true, withPrice(10.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock)),
				)),
				makeInstanceType("expensive-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeReserved, true, withPrice(2.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock)),
					makeOffering(karpv1.CapacityTypeReserved, true, withPrice(10.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock)),
				)),
			})
			expectInstanceTypes(kept, "cheap-instance")
			expectInstanceTypes(rejected, "expensive-instance")
			Expect(kept[0].Offerings).To(HaveLen(1))
		})
		DescribeTable(
			"OfferingSelection",
			func(expectedReservationID string, offerings ...*cloudprovider.Offering) {
				f := filter.CapacityBlockFilter(
					scheduling.NewRequirements(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpExists),
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpNotIn, "forbidden-zone"),
					))
				kept, _ := f.FilterReject([]*cloudprovider.InstanceType{makeInstanceType("instance", withOfferings(offerings...))})
				Expect(kept[0].Offerings).To(HaveLen(1))
				Expect(kept[0].Offerings[0].ReservationID()).To(Equal(expectedReservationID))
			},
			Entry(
				"should select the cheapest offering",
				"cheapest",
				makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withReservationID("cheapest")),
				makeOffering(karpv1.CapacityTypeReserved, true, withPrice(2.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withReservationID("expensive")),
			),
			Entry(
				"should not select unavailable offerings",
				"cheapest-available",
				makeOffering(karpv1.CapacityTypeReserved, false, withPrice(1.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withReservationID("cheapest")),
				makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.5), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withReservationID("cheapest-available")),
				makeOffering(karpv1.CapacityTypeReserved, true, withPrice(2.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withReservationID("expensive")),
			),
			Entry(
				"should not select incompatible offerings",
				"cheapest-compatible",
				makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withZone("forbidden-zone"), withReservationID("cheapest")),
				makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.5), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withReservationID("cheapest-compatible")),
				makeOffering(karpv1.CapacityTypeReserved, true, withPrice(2.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withReservationID("expensive")),
			),
		)
		DescribeTable(
			"shouldn't filter instance types when the capacity reservation type is not capacity-block",
			func(crt v1.CapacityReservationType) {
				f := filter.CapacityBlockFilter(scheduling.NewRequirements(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpExists)))
				kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
					makeInstanceType("cheap-instance", withOfferings(
						makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.0), withCapacityReservationType(crt)),
						makeOffering(karpv1.CapacityTypeReserved, true, withPrice(10.0), withCapacityReservationType(crt)),
					)),
					makeInstanceType("expensive-instance", withOfferings(
						makeOffering(karpv1.CapacityTypeReserved, true, withPrice(2.0), withCapacityReservationType(crt)),
						makeOffering(karpv1.CapacityTypeReserved, true, withPrice(10.0), withCapacityReservationType(crt)),
					)),
				})
				expectInstanceTypes(kept, "cheap-instance", "expensive-instance")
				Expect(rejected).To(BeEmpty())
				for _, it := range kept {
					Expect(it.Offerings).To(HaveLen(2))
				}
			},
			lo.FilterMap(v1.CapacityReservationType("").Values(), func(crt v1.CapacityReservationType, _ int) (TableEntry, bool) {
				return Entry(fmt.Sprintf("when the capacity reservation type is %q", string(crt)), crt), crt != v1.CapacityReservationTypeCapacityBlock
			}),
		)
		It("shouldn't filter instance types when the requirements aren't compatible with capacity type reserved", func() {
			f := filter.CapacityBlockFilter(scheduling.NewRequirements(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpNotIn, karpv1.CapacityTypeReserved)))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("cheap-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock)),
					makeOffering(karpv1.CapacityTypeOnDemand, true, withPrice(1.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock)),
				)),
				makeInstanceType("expensive-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeReserved, true, withPrice(2.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock)),
					makeOffering(karpv1.CapacityTypeOnDemand, true, withPrice(2.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock)),
				)),
			})
			expectInstanceTypes(kept, "cheap-instance", "expensive-instance")
			Expect(rejected).To(BeEmpty())
			for _, it := range kept {
				Expect(it.Offerings).To(HaveLen(2))
			}
		})
		It("falls through (keeps instance types) when no capacity block is launchable, so a mixed NodeClaim isn't blocked", func() {
			// A full-but-healthy capacity block is Available=true with ReservationCapacity=0 (capacity/availability
			// decoupled), so shouldFilter sees it but Launchable rejects it — leaving no block to pin. Rather than reject
			// everything (which would block a NodeClaim that also allows on-demand/spot), the filter passes instance types
			// through and lets getCapacityType fall back. A reserved-only NodeClaim with no launchable offering is removed
			// upstream by CompatibleLaunchableFilter, so this can't launch a non-reserved node for a reserved-only request.
			f := filter.CapacityBlockFilter(scheduling.NewRequirements(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpExists)))
			// makeOffering defaults a reserved fixture to positive capacity, so zero it on the result to model a full block.
			fullBlock := makeOffering(karpv1.CapacityTypeReserved, true, withPrice(1.0), withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock))
			fullBlock.ReservationCapacity = 0
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("full-block-with-ondemand", withOfferings(fullBlock, makeOffering(karpv1.CapacityTypeOnDemand, true, withPrice(2.0)))),
			})
			expectInstanceTypes(kept, "full-block-with-ondemand")
			Expect(rejected).To(BeEmpty())
		})
	})

	Context("ReservedOfferingFilter", func() {
		var f filter.Filter
		BeforeEach(func() {
			f = filter.ReservedOfferingFilter(scheduling.NewRequirements(scheduling.NewRequirement(
				karpv1.CapacityTypeLabelKey,
				corev1.NodeSelectorOpExists,
			)))
		})

		It("shouldn't filter instance types if there are no available reserved offerings", func() {
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("non-reserved-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
				)),
				makeInstanceType("reserved-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
					makeOffering(karpv1.CapacityTypeReserved, false),
				)),
			})
			expectInstanceTypes(kept, "non-reserved-instance", "reserved-instance")
			Expect(rejected).To(BeEmpty())
		})
		It("should only include one reserved offering per instance pool", func() {
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("non-reserved-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
				)),
				makeInstanceType("reserved-instance-a", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
					// NOTE: Being a little hacky by using the reservation ID as an indicator for if the reservation should be kept.
					// This makes an assumption that the reservation ID is not used by the underlying filter - this isn't actually
					// modeling the same reservation in multiple zones
					makeOffering(karpv1.CapacityTypeReserved, true, withZone("1"), withReservationID("kept"), withReservationCapacity(5)),
					makeOffering(karpv1.CapacityTypeReserved, true, withZone("2"), withReservationID("kept"), withReservationCapacity(6)),
					makeOffering(karpv1.CapacityTypeReserved, true, withZone("2"), withReservationID("rejected"), withReservationCapacity(5)),
				)),
				makeInstanceType("reserved-instance-b", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
					// We should keep the offering with less capacity since the one with greater capacity is unavailable
					makeOffering(karpv1.CapacityTypeReserved, true, withZone("1"), withReservationID("kept"), withReservationCapacity(1)),
					makeOffering(karpv1.CapacityTypeReserved, false, withZone("1"), withReservationID("rejected"), withReservationCapacity(2)),
				)),
			})
			expectInstanceTypes(kept, "reserved-instance-a", "reserved-instance-b")
			expectInstanceTypes(rejected, "non-reserved-instance")
			Expect(len(kept[0].Offerings)).To(Equal(2))
			for _, it := range kept {
				for _, o := range it.Offerings {
					Expect(o.ReservationID()).To(Equal("kept"))
				}
			}
		})
		It("shouldn't filter instance types if the requirements are not compatible with reserved offerings", func() {
			f = filter.ReservedOfferingFilter(scheduling.NewRequirements(scheduling.NewRequirement(
				karpv1.CapacityTypeLabelKey,
				corev1.NodeSelectorOpNotIn,
				karpv1.CapacityTypeReserved,
			)))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("non-reserved-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
				)),
				makeInstanceType("reserved-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
					makeOffering(karpv1.CapacityTypeReserved, true, withZone("1")),
				)),
			})
			expectInstanceTypes(kept, "non-reserved-instance", "reserved-instance")
			Expect(rejected).To(BeEmpty())
			Expect(lo.Map(kept, func(it *cloudprovider.InstanceType, _ int) int {
				return len(it.Offerings)
			})).To(ConsistOf(2, 3))
		})
		It("should drop a full reserved offering in a zone and reject an instance whose only reserved offering is full", func() {
			// makeOffering auto-bumps a reserved fixture to positive capacity, so zero it explicitly to model a FULL-but-healthy
			// reservation (Available=true, ReservationCapacity=0). A full reservation can't be launched into, so the filter must
			// skip it (and reject the instance type if that leaves no capacity-bearing reserved offering), yielding the
			// pre-launch ICE as before.
			fullZone2 := makeOffering(karpv1.CapacityTypeReserved, true, withZone("2"), withReservationID("full"))
			fullZone2.ReservationCapacity = 0
			fullOnly := makeOffering(karpv1.CapacityTypeReserved, true, withZone("1"), withReservationID("full"))
			fullOnly.ReservationCapacity = 0
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				// Zone 1 has a launchable reserved offering; zone 2's only reserved offering is full. The full offering is
				// dropped, leaving just the launchable zone-1 offering, so the instance type is kept.
				makeInstanceType("reserved-instance-mixed-zones", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
					makeOffering(karpv1.CapacityTypeReserved, true, withZone("1"), withReservationID("launchable"), withReservationCapacity(5)),
					fullZone2,
				)),
				// The instance type whose only reserved offering is full has no capacity-bearing reserved offering to
				// launch into, so it is rejected.
				makeInstanceType("reserved-instance-full-only", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true),
					makeOffering(karpv1.CapacityTypeSpot, true),
					fullOnly,
				)),
			})
			expectInstanceTypes(kept, "reserved-instance-mixed-zones")
			expectInstanceTypes(rejected, "reserved-instance-full-only")
			Expect(kept[0].Offerings).To(HaveLen(1))
			Expect(kept[0].Offerings[0].ReservationID()).To(Equal("launchable"))
		})
	})

	Context("ExoticInstanceFilter", func() {
		var f filter.Filter
		BeforeEach(func() {
			f = filter.ExoticInstanceTypeFilter(scheduling.NewRequirements())
		})

		DescribeTable(
			"should reject instance types with exotic resources",
			func(resourceName corev1.ResourceName) {
				kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
					makeInstanceType("generic-instance-type"),
					makeInstanceType("exotic-instance-type", withResource(resourceName, resource.MustParse("1"))),
				})
				expectInstanceTypes(kept, "generic-instance-type")
				expectInstanceTypes(rejected, "exotic-instance-type")
			},
			lo.Map(v1.WellKnownExoticResources.UnsortedList(), func(resource corev1.ResourceName, _ int) TableEntry {
				return Entry(string(resource), resource)
			}),
		)
		DescribeTable(
			"should not reject instance types with normal resources",
			func(resourceName corev1.ResourceName) {
				kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
					makeInstanceType("generic-instance-type", withResource(resourceName, resource.MustParse("1"))),
					makeInstanceType("exotic-instance-type", withResource(v1.WellKnownExoticResources.UnsortedList()[0], resource.MustParse("1"))),
				})
				expectInstanceTypes(kept, "generic-instance-type")
				expectInstanceTypes(rejected, "exotic-instance-type")
			},
			lo.Map(v1.WellKnownResources.Difference(v1.WellKnownExoticResources).UnsortedList(), func(resource corev1.ResourceName, _ int) TableEntry {
				return Entry(string(resource), resource)
			}),
		)
		It("should reject metal instance types", func() {
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("generic-instance-type"),
				makeInstanceType("generic-instance-type-metal", withRequirements(scheduling.NewRequirement(
					v1.LabelInstanceSize,
					corev1.NodeSelectorOpIn,
					"metal",
				))),
			})
			expectInstanceTypes(kept, "generic-instance-type")
			expectInstanceTypes(rejected, "generic-instance-type-metal")
		})
		It("should include metal instance types and those with exotic resources if there are no other options", func() {
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("exotic-instance-type", withResource(v1.WellKnownExoticResources.UnsortedList()[0], resource.MustParse("1"))),
				makeInstanceType("generic-instance-type-metal", withRequirements(scheduling.NewRequirement(
					v1.LabelInstanceSize,
					corev1.NodeSelectorOpIn,
					"metal",
				))),
			})
			expectInstanceTypes(kept, "generic-instance-type-metal", "exotic-instance-type")
			Expect(rejected).To(BeEmpty())
		})
		It("should include instance types with exotic resources if minValues is set", func() {
			f = filter.ExoticInstanceTypeFilter(scheduling.NewRequirements(scheduling.NewRequirementWithFlexibility(
				corev1.LabelInstanceTypeStable,
				corev1.NodeSelectorOpExists,
				lo.ToPtr(2),
			)))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("generic-instance-type"),
				makeInstanceType("exotic-instance-type", withResource(v1.WellKnownExoticResources.UnsortedList()[0], resource.MustParse("1"))),
			})
			expectInstanceTypes(kept, "generic-instance-type", "exotic-instance-type")
			Expect(rejected).To(BeEmpty())
		})
	})

	Context("SpotOfferingFilter", func() {
		It("should filter out expensive spot offerings while keeping instance types with remaining offerings", func() {
			f := filter.SpotOfferingFilter(scheduling.NewRequirements(
				scheduling.NewRequirement(
					karpv1.CapacityTypeLabelKey,
					corev1.NodeSelectorOpExists,
				),
				scheduling.NewRequirement(
					"test.karpenter.sh/tag",
					corev1.NodeSelectorOpExists,
				),
			))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				// On-demand instance should be kept with all offerings
				makeInstanceType("od-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true, withPrice(5.0), withTag("kept")), // cheapest od offering
					makeOffering(karpv1.CapacityTypeOnDemand, true, withPrice(10.0), withTag("kept")),
				)),
				// Instance with cheap spot offerings should be kept with all offerings
				makeInstanceType("cheap-spot-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(1.0), withTag("kept")),
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(2.0), withTag("kept")),
				)),
				// Instance with mixed spot offerings should be kept but expensive spot offering filtered out
				makeInstanceType("mixed-spot-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(1.0), withTag("kept")),
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(10.0), withTag("rejected")), // should be filtered
				)),
			})
			expectInstanceTypes(kept, "od-instance", "cheap-spot-instance", "mixed-spot-instance")
			Expect(rejected).To(BeEmpty())
			Expect(lo.Map(kept, func(it *cloudprovider.InstanceType, _ int) int {
				return len(it.Offerings)
			})).To(ConsistOf(2, 2, 1))
			// Check that all kept offerings have tag="kept"
			for _, it := range kept {
				for _, o := range it.Offerings {
					Expect(o.Requirements.Get("test.karpenter.sh/tag").Any()).To(Equal("kept"))
				}
			}
		})
		It("should filter expensive spot offerings against an additional on-demand class capacity type", func() {
			const onDemandAlt = "on-demand-alt"
			registration.OnDemandClassCapacityTypes(onDemandAlt)
			f := filter.SpotOfferingFilter(scheduling.NewRequirements(
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeSpot, onDemandAlt),
			))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("alt-instance", withOfferings(makeOffering(onDemandAlt, true, withPrice(5.0)))),
				makeInstanceType("cheap-spot-instance", withOfferings(makeOffering(karpv1.CapacityTypeSpot, true, withPrice(1.0)))),
				makeInstanceType("expensive-spot-instance", withOfferings(makeOffering(karpv1.CapacityTypeSpot, true, withPrice(10.0)))),
			})
			expectInstanceTypes(kept, "alt-instance", "cheap-spot-instance")
			expectInstanceTypes(rejected, "expensive-spot-instance")
		})
		It("should reject instance types with no remaining offerings after filtering", func() {
			f := filter.SpotOfferingFilter(scheduling.NewRequirements(
				scheduling.NewRequirement(
					karpv1.CapacityTypeLabelKey,
					corev1.NodeSelectorOpExists,
				),
				scheduling.NewRequirement(
					"test.karpenter.sh/tag",
					corev1.NodeSelectorOpExists,
				),
			))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("od-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true, withPrice(5.0), withTag("kept")),
				)),
				// Instance with only expensive spot offerings should be rejected
				makeInstanceType("expensive-spot-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(10.0), withTag("kept")),
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(15.0), withTag("kept")),
				)),
			})
			expectInstanceTypes(kept, "od-instance")
			expectInstanceTypes(rejected, "expensive-spot-instance")
			Expect(kept[0].Offerings).To(HaveLen(1))
			for _, o := range kept[0].Offerings {
				Expect(o.Requirements.Get("test.karpenter.sh/tag").Any()).To(Equal("kept"))
			}
		})
		It("should not filter when no on-demand offerings exist", func() {
			f := filter.SpotOfferingFilter(scheduling.NewRequirements(
				scheduling.NewRequirement(
					karpv1.CapacityTypeLabelKey,
					corev1.NodeSelectorOpExists,
				),
				scheduling.NewRequirement(
					"test.karpenter.sh/tag",
					corev1.NodeSelectorOpExists,
				),
			))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("spot-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(10.0), withTag("kept")),
				)),
			})
			expectInstanceTypes(kept, "spot-instance")
			Expect(rejected).To(BeEmpty())
			Expect(kept[0].Offerings).To(HaveLen(1))
			for _, o := range kept[0].Offerings {
				Expect(o.Requirements.Get("test.karpenter.sh/tag").Any()).To(Equal("kept"))
			}
		})
		It("should not filter when requirements don't support both spot and on-demand", func() {
			f := filter.SpotOfferingFilter(scheduling.NewRequirements(
				scheduling.NewRequirement(
					karpv1.CapacityTypeLabelKey,
					corev1.NodeSelectorOpIn,
					karpv1.CapacityTypeSpot,
				),
				scheduling.NewRequirement(
					"test.karpenter.sh/tag",
					corev1.NodeSelectorOpExists,
				),
			))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("spot-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(10.0), withTag("kept")),
				)),
			})
			expectInstanceTypes(kept, "spot-instance")
			Expect(rejected).To(BeEmpty())
			Expect(kept[0].Offerings).To(HaveLen(1))
			for _, o := range kept[0].Offerings {
				Expect(o.Requirements.Get("test.karpenter.sh/tag").Any()).To(Equal("kept"))
			}
		})
		It("should not filter when minValues is set", func() {
			f := filter.SpotOfferingFilter(scheduling.NewRequirements(
				scheduling.NewRequirement(
					karpv1.CapacityTypeLabelKey,
					corev1.NodeSelectorOpExists,
				),
				scheduling.NewRequirement(
					"test.karpenter.sh/tag",
					corev1.NodeSelectorOpExists,
				),
				scheduling.NewRequirementWithFlexibility(
					corev1.LabelInstanceTypeStable,
					corev1.NodeSelectorOpExists,
					lo.ToPtr(2),
				),
			))
			kept, rejected := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("od-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeOnDemand, true, withPrice(5.0), withTag("kept")),
				)),
				makeInstanceType("expensive-spot-instance", withOfferings(
					makeOffering(karpv1.CapacityTypeSpot, true, withPrice(10.0), withTag("kept")),
				)),
			})
			expectInstanceTypes(kept, "od-instance", "expensive-spot-instance")
			Expect(rejected).To(BeEmpty())
			Expect(lo.Map(kept, func(it *cloudprovider.InstanceType, _ int) int {
				return len(it.Offerings)
			})).To(ConsistOf(1, 1))
			for _, it := range kept {
				for _, o := range it.Offerings {
					Expect(o.Requirements.Get("test.karpenter.sh/tag").Any()).To(Equal("kept"))
				}
			}
		})
	})
})

func expectInstanceTypes(instanceTypes []*cloudprovider.InstanceType, names ...string) {
	GinkgoHelper()
	resolvedNames := lo.Map(instanceTypes, func(it *cloudprovider.InstanceType, _ int) string {
		return it.Name
	})
	Expect(resolvedNames).To(ConsistOf(lo.Map(names, func(n string, _ int) any { return n })...))
}

type mockInstanceTypeOptions = option.Function[cloudprovider.InstanceType]

func withRequirements(reqs ...*scheduling.Requirement) mockInstanceTypeOptions {
	return func(it *cloudprovider.InstanceType) {
		if it.Requirements == nil {
			it.Requirements = scheduling.NewRequirements()
		}
		it.Requirements.Add(reqs...)
	}
}

func withResource(name corev1.ResourceName, quantity resource.Quantity) mockInstanceTypeOptions {
	return func(it *cloudprovider.InstanceType) {
		if it.Capacity == nil {
			it.Capacity = corev1.ResourceList{}
		}
		it.Capacity[name] = quantity
	}
}

func withOfferings(offerings ...*cloudprovider.Offering) mockInstanceTypeOptions {
	return func(it *cloudprovider.InstanceType) {
		it.Offerings = offerings
	}
}

//nolint:gosec
func makeInstanceType(name string, opts ...mockInstanceTypeOptions) *cloudprovider.InstanceType {
	instanceType := option.Resolve(opts...)
	rand.Shuffle(len(instanceType.Offerings), func(i, j int) {
		instanceType.Offerings[i], instanceType.Offerings[j] = instanceType.Offerings[j], instanceType.Offerings[i]
	})
	instanceType.Name = name
	instanceType.Overhead = &cloudprovider.InstanceTypeOverhead{
		KubeReserved:      corev1.ResourceList{},
		SystemReserved:    corev1.ResourceList{},
		EvictionThreshold: corev1.ResourceList{},
	}
	return instanceType
}

type mockOfferingOptions = option.Function[cloudprovider.Offering]

func withReservationCapacity(capacity int) mockOfferingOptions {
	return func(o *cloudprovider.Offering) {
		o.ReservationCapacity = capacity
	}
}

func withReservationID(id string) mockOfferingOptions {
	return func(o *cloudprovider.Offering) {
		if o.Requirements == nil {
			o.Requirements = scheduling.NewRequirements()
		}
		o.Requirements.Add(scheduling.NewRequirement(
			v1.LabelCapacityReservationID,
			corev1.NodeSelectorOpIn,
			id,
		))
	}
}

func withCapacityReservationType(crt v1.CapacityReservationType) mockOfferingOptions {
	return func(o *cloudprovider.Offering) {
		if o.Requirements == nil {
			o.Requirements = scheduling.NewRequirements()
		}
		o.Requirements.Add(scheduling.NewRequirement(
			v1.LabelCapacityReservationType,
			corev1.NodeSelectorOpIn,
			string(crt),
		))
	}
}

func withZone(zone string) mockOfferingOptions {
	return func(o *cloudprovider.Offering) {
		if o.Requirements == nil {
			o.Requirements = scheduling.NewRequirements()
		}
		o.Requirements.Add(scheduling.NewRequirement(
			corev1.LabelTopologyZone,
			corev1.NodeSelectorOpIn,
			zone,
		))
	}
}

func withPrice(price float64) mockOfferingOptions {
	return func(o *cloudprovider.Offering) {
		o.Price = price
	}
}

func withTag(tag string) mockOfferingOptions {
	return func(o *cloudprovider.Offering) {
		if o.Requirements == nil {
			o.Requirements = scheduling.NewRequirements()
		}
		o.Requirements.Add(scheduling.NewRequirement(
			"test.karpenter.sh/tag",
			corev1.NodeSelectorOpIn,
			tag,
		))
	}
}

var _ = Describe("Launchable / full-reservation handling (capacity-availability decoupled)", func() {
	// full builds a reserved offering that is healthy (Available=true) but out of capacity (ReservationCapacity=0).
	full := func(opts ...mockOfferingOptions) *cloudprovider.Offering {
		o := makeOffering(karpv1.CapacityTypeReserved, true, opts...)
		o.ReservationCapacity = 0
		return o
	}

	Context("CapacityBlockFilter", func() {
		It("does not select a full capacity block, preferring a launchable (pricier) one", func() {
			f := filter.CapacityBlockFilter(scheduling.NewRequirements(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpExists)))
			kept, _ := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("cheap-but-full", withOfferings(full(withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withPrice(1.0)))),
				makeInstanceType("pricier-launchable", withOfferings(makeOffering(karpv1.CapacityTypeReserved, true, withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withPrice(10.0), withReservationCapacity(1)))),
			})
			Expect(kept).To(HaveLen(1))
			Expect(kept[0].Name).To(Equal("pricier-launchable"))
		})
	})

	Context("CapacityReservationTypeFilter", func() {
		It("does not select a partition whose only offering is full over a launchable one, even if cheaper", func() {
			f := filter.CapacityReservationTypeFilter(scheduling.NewRequirements(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeReserved)))
			kept, _ := f.FilterReject([]*cloudprovider.InstanceType{
				makeInstanceType("full-default", withOfferings(full(withCapacityReservationType(v1.CapacityReservationTypeDefault), withPrice(1.0), withInterruptible(false)))),
				makeInstanceType("launchable-block", withOfferings(makeOffering(karpv1.CapacityTypeReserved, true, withCapacityReservationType(v1.CapacityReservationTypeCapacityBlock), withPrice(10.0), withReservationCapacity(1)))),
			})
			Expect(kept).To(HaveLen(1))
			Expect(kept[0].Name).To(Equal("launchable-block"))
		})
	})
})

func makeOffering(capacityType string, available bool, opts ...mockOfferingOptions) *cloudprovider.Offering {
	offering := option.Resolve(opts...)
	if offering.Requirements == nil {
		offering.Requirements = scheduling.NewRequirements()
	}
	offering.Requirements.Add(scheduling.NewRequirement(
		karpv1.CapacityTypeLabelKey,
		corev1.NodeSelectorOpIn,
		capacityType,
	))
	offering.Available = available
	// Fixtures model offerings the NodeClass can launch; core requires Compatible for an offering to be Launchable.
	offering.Compatible = true
	// A reserved offering models a real capacity reservation, which is only launchable when it has remaining capacity.
	// Since availability and capacity are independent axes, default a reserved fixture to a positive ReservationCapacity
	// (a launchable reservation). Tests that want a FULL reservation set ReservationCapacity=0 explicitly on the result.
	if capacityType == karpv1.CapacityTypeReserved && offering.ReservationCapacity == 0 {
		offering.ReservationCapacity = 1
	}
	return offering
}

func withCapacityOverride(capacityOverride corev1.ResourceList) mockOfferingOptions {
	return func(o *cloudprovider.Offering) {
		o.CapacityOverride = capacityOverride
	}
}

func withInterruptible(interruptible bool) mockOfferingOptions {
	return func(o *cloudprovider.Offering) {
		if o.Requirements == nil {
			o.Requirements = scheduling.NewRequirements()
		}
		o.Requirements.Add(scheduling.NewRequirement(
			v1.LabelCapacityReservationInterruptible,
			corev1.NodeSelectorOpIn,
			strconv.FormatBool(interruptible),
		))
	}
}
