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

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const selfOwnerID = "012345678901"
const altOwnerID = "123456789012"

var discoveryTags = map[string]string{
	"karpenter.sh/discovery": "test",
}

var capacityBlockTags = map[string]string{
	"reservation-type": "capacity-block",
}

var interruptibleTags = map[string]string{
	"reservation-interruptible": "true",
}

var _ = Describe("NodeClass Capacity Reservation Reconciler", func() {
	BeforeEach(func() {
		awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{
			CapacityReservations: []ec2types.CapacityReservation{
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1a"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr(selfOwnerID),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
					CapacityReservationId:  lo.ToPtr("cr-m5.large-1a-1"),
					AvailableInstanceCount: lo.ToPtr[int32](10),
					TotalInstanceCount:     lo.ToPtr[int32](12),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
					Interruptible:          lo.ToPtr(false),
				},
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1a"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr(selfOwnerID),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
					CapacityReservationId:  lo.ToPtr("cr-m5.large-1a-2"),
					AvailableInstanceCount: lo.ToPtr[int32](10),
					Tags:                   utils.EC2MergeTags(discoveryTags),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
					Interruptible:          lo.ToPtr(false),
				},
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1a"),
					InstanceType:           lo.ToPtr("p5.48xlarge"),
					OwnerId:                lo.ToPtr(altOwnerID),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
					CapacityReservationId:  lo.ToPtr("cr-p5.48xlarge-1a"),
					AvailableInstanceCount: lo.ToPtr[int32](2),
					Tags:                   utils.EC2MergeTags(capacityBlockTags),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeCapacityBlock,
					EndDate:                lo.ToPtr(awsEnv.Clock.Now().Add(time.Hour * 24)),
					Interruptible:          lo.ToPtr(false),
				},
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1b"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr(selfOwnerID),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
					CapacityReservationId:  lo.ToPtr("cr-m5.large-1b-1"),
					AvailableInstanceCount: lo.ToPtr[int32](15),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
					Interruptible:          lo.ToPtr(false),
				},
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1b"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr(altOwnerID),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
					CapacityReservationId:  lo.ToPtr("cr-m5.large-1b-2"),
					AvailableInstanceCount: lo.ToPtr[int32](15),
					Tags:                   utils.EC2MergeTags(discoveryTags),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
					Interruptible:          lo.ToPtr(false),
				},
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1a"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr(selfOwnerID),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaOpen,
					CapacityReservationId:  lo.ToPtr("cr-m5.large-1a-3"),
					AvailableInstanceCount: lo.ToPtr[int32](5),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
					Interruptible:          lo.ToPtr(false),
				},
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1a"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr(selfOwnerID),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaOpen,
					CapacityReservationId:  lo.ToPtr("cr-i-m5.large-1a-1"),
					AvailableInstanceCount: lo.ToPtr[int32](10),
					Tags:                   utils.EC2MergeTags(interruptibleTags),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
					Interruptible:          lo.ToPtr(true),
				},
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1a"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr(selfOwnerID),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
					CapacityReservationId:  lo.ToPtr("cr-nil-interruptible"),
					AvailableInstanceCount: lo.ToPtr[int32](5),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
					// Interruptible intentionally omitted (nil) — this is the default
					// for standard ODCRs and capacity blocks returned by the EC2 API
				},
			},
		})
	})
	It("should handle capacity reservations with nil Interruptible field", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			ID: "cr-nil-interruptible",
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(1))
		Expect(nodeClass.Status.CapacityReservations[0].ID).To(Equal("cr-nil-interruptible"))
		Expect(nodeClass.Status.CapacityReservations[0].Interruptible).To(BeFalse())
	})
	It("should resolve capacity reservations by ID", func() {
		const targetID = "cr-m5.large-1a-1"
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			ID: targetID,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(1))
		Expect(nodeClass.Status.CapacityReservations[0]).To(Equal(v1.CapacityReservation{
			ID:                    targetID,
			InstanceMatchCriteria: string(ec2types.InstanceMatchCriteriaTargeted),
			OwnerID:               selfOwnerID,
			InstanceType:          "m5.large",
			AvailabilityZone:      "test-zone-1a",
			EndTime:               nil,
			ReservationType:       v1.CapacityReservationTypeDefault,
			State:                 v1.CapacityReservationStateActive,
		}))
	})
	It("should resolve capacity reservations by tags", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			Tags: discoveryTags,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(2))
		Expect(lo.Map(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return cr.ID
		})).To(ContainElements("cr-m5.large-1a-2", "cr-m5.large-1b-2"))
	})
	It("should resolve capacity reservations by tags + owner", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			Tags:    discoveryTags,
			OwnerID: selfOwnerID,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(1))
		Expect(lo.Map(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return cr.ID
		})).To(ContainElements("cr-m5.large-1a-2"))
	})
	It("should resolve capacity reservations by instance match criteria 'open'", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			InstanceMatchCriteria: "open",
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(2))
		Expect(lo.Map(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return cr.ID
		})).To(ContainElements("cr-m5.large-1a-3", "cr-i-m5.large-1a-1"))
		for _, cr := range nodeClass.Status.CapacityReservations {
			Expect(cr.InstanceMatchCriteria).To(Equal("open"))
		}
	})
	It("should resolve capacity reservations by instance match criteria 'targeted'", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			InstanceMatchCriteria: "targeted",
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(6))
		Expect(lo.Map(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return cr.ID
		})).To(ContainElements("cr-m5.large-1a-1", "cr-m5.large-1a-2", "cr-p5.48xlarge-1a", "cr-m5.large-1b-1", "cr-m5.large-1b-2", "cr-nil-interruptible"))
		for _, cr := range nodeClass.Status.CapacityReservations {
			Expect(cr.InstanceMatchCriteria).To(Equal("targeted"))
		}
	})
	It("should resolve capacity reservations by instance match criteria with tags", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			InstanceMatchCriteria: "targeted",
			Tags:                  discoveryTags,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(2))
		Expect(lo.Map(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return cr.ID
		})).To(ContainElements("cr-m5.large-1a-2", "cr-m5.large-1b-2"))
		for _, cr := range nodeClass.Status.CapacityReservations {
			Expect(cr.InstanceMatchCriteria).To(Equal("targeted"))
		}
	})
	It("should resolve capacity reservations by instance match criteria with tags and owner", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			InstanceMatchCriteria: "targeted",
			Tags:                  discoveryTags,
			OwnerID:               selfOwnerID,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(1))
		Expect(nodeClass.Status.CapacityReservations[0].ID).To(Equal("cr-m5.large-1a-2"))
		Expect(nodeClass.Status.CapacityReservations[0].InstanceMatchCriteria).To(Equal("targeted"))
		Expect(nodeClass.Status.CapacityReservations[0].OwnerID).To(Equal(selfOwnerID))
	})
	It("should exclude expired capacity reservations", func() {
		out := awsEnv.EC2API.DescribeCapacityReservationsOutput.Clone()
		targetReservationID := *out.CapacityReservations[0].CapacityReservationId
		out.CapacityReservations[0].EndDate = lo.ToPtr(awsEnv.Clock.Now().Add(time.Hour))
		awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(out)

		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			ID: targetReservationID,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(1))
		Expect(lo.Map(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return cr.ID
		})).To(ContainElements(targetReservationID))

		awsEnv.Clock.Step(2 * time.Hour)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(0))
	})
	DescribeTable(
		"should exclude non-active capacity reservations",
		func(state ec2types.CapacityReservationState) {
			out := awsEnv.EC2API.DescribeCapacityReservationsOutput.Clone()
			targetReservationID := *out.CapacityReservations[0].CapacityReservationId
			out.CapacityReservations[0].State = state
			awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(out)

			nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
				ID: targetReservationID,
			})
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
			Expect(nodeClass.Status.CapacityReservations).To(HaveLen(0))
		},
		lo.FilterMap(ec2types.CapacityReservationStateActive.Values(), func(state ec2types.CapacityReservationState, _ int) (TableEntry, bool) {
			return Entry(string(state), state), state != ec2types.CapacityReservationStateActive
		}),
	)
	It("should discover capacity block reservations", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			Tags: capacityBlockTags,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(1))
		cr := nodeClass.Status.CapacityReservations[0]
		Expect(cr.ID).To(Equal("cr-p5.48xlarge-1a"))
		Expect(cr.ReservationType).To(Equal(v1.CapacityReservationTypeCapacityBlock))
		Expect(cr.State).To(Equal(v1.CapacityReservationStateActive))
	})
	It("should mark capacity blocks as expiring 40 minutes prior to their endDate", func() {
		out := awsEnv.EC2API.DescribeCapacityReservationsOutput.Clone()
		for i := range out.CapacityReservations {
			if out.CapacityReservations[i].ReservationType != ec2types.CapacityReservationTypeCapacityBlock {
				continue
			}
			out.CapacityReservations[i].EndDate = lo.ToPtr(awsEnv.Clock.Now().Add(time.Minute * 40))
		}
		awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(out)
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			Tags: capacityBlockTags,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(1))
		cr := nodeClass.Status.CapacityReservations[0]
		Expect(cr.ID).To(Equal("cr-p5.48xlarge-1a"))
		Expect(cr.ReservationType).To(Equal(v1.CapacityReservationTypeCapacityBlock))
		Expect(cr.State).To(Equal(v1.CapacityReservationStateExpiring))
	})
	It("shouldn't mark default capacity reservations as expiring 40 minutes prior to their endDate", func() {
		out := awsEnv.EC2API.DescribeCapacityReservationsOutput.Clone()
		for i := range out.CapacityReservations {
			out.CapacityReservations[i].EndDate = lo.ToPtr(awsEnv.Clock.Now().Add(time.Minute * 40))
		}
		awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(out)
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			Tags: discoveryTags,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(2))
		for _, cr := range nodeClass.Status.CapacityReservations {
			Expect(cr.ReservationType).To(Equal(v1.CapacityReservationTypeDefault))
			Expect(cr.State).To(Equal(v1.CapacityReservationStateActive))
		}
	})
	DescribeTable(
		"should update status condition on nodeClass as Ready",
		func(reservedCapacity bool) {
			coreoptions.FromContext(ctx).FeatureGates.ReservedCapacity = reservedCapacity
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.Status.Conditions).To(HaveLen(lo.Ternary(reservedCapacity, 8, 7)))
			Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsTrue()).To(BeTrue())
		},
		Entry("when reserved capacity feature flag is enabled", true),
		Entry("when reserved capacity feature flag is disabled", false),
	)
	It("should discover interruptible reservations", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			Tags: interruptibleTags,
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeCapacityReservationsReady).IsTrue()).To(BeTrue())
		Expect(nodeClass.Status.CapacityReservations).To(HaveLen(1))
		cr := nodeClass.Status.CapacityReservations[0]
		Expect(cr.ID).To(Equal("cr-i-m5.large-1a-1"))
		Expect(cr.Interruptible).To(Equal(true))
		Expect(cr.State).To(Equal(v1.CapacityReservationStateActive))
	})
	It("should publish capacity reservation available/total instance gauges", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			ID: "cr-m5.large-1a-1",
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)

		available := capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_available_instances", nodeClass.Name)
		Expect(available).To(HaveLen(1))
		Expect(available[0].labels).To(Equal(map[string]string{
			"nodeclass":               nodeClass.Name,
			"capacity_reservation_id": "cr-m5.large-1a-1",
			"instance_type":           "m5.large",
			"zone":                    "test-zone-1a",
		}))
		Expect(available[0].value).To(Equal(float64(10)))

		total := capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_total_instances", nodeClass.Name)
		Expect(total).To(HaveLen(1))
		Expect(total[0].labels).To(Equal(available[0].labels))
		Expect(total[0].value).To(Equal(float64(12)))
	})
	It("should delete capacity reservation gauges when the reservation is deselected", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			ID: "cr-m5.large-1a-1",
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		Expect(capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_available_instances", nodeClass.Name)).To(HaveLen(1))
		Expect(capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_total_instances", nodeClass.Name)).To(HaveLen(1))

		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		nodeClass.Spec.CapacityReservationSelectorTerms = nil
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		Expect(capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_available_instances", nodeClass.Name)).To(BeEmpty())
		Expect(capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_total_instances", nodeClass.Name)).To(BeEmpty())
	})
	It("should delete capacity reservation gauges when the EC2NodeClass is deleted", func() {
		nodeClass.Spec.CapacityReservationSelectorTerms = append(nodeClass.Spec.CapacityReservationSelectorTerms, v1.CapacityReservationSelectorTerm{
			ID: "cr-m5.large-1a-1",
		})
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		Expect(capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_available_instances", nodeClass.Name)).To(HaveLen(1))
		Expect(capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_total_instances", nodeClass.Name)).To(HaveLen(1))

		Expect(env.Client.Delete(ctx, nodeClass)).To(Succeed())
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		Expect(capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_available_instances", nodeClass.Name)).To(BeEmpty())
		Expect(capacityReservationGaugeValues("karpenter_ec2nodeclasses_capacity_reservation_total_instances", nodeClass.Name)).To(BeEmpty())
	})
})

type capacityReservationGauge struct {
	labels map[string]string
	value  float64
}

// capacityReservationGaugeValues gathers the named gauge family from the controller-runtime
// registry and returns only the series recorded for the given EC2NodeClass, since series from
// other specs (with different EC2NodeClass names) share the registry.
func capacityReservationGaugeValues(name, nodeClassName string) []capacityReservationGauge {
	families, err := crmetrics.Registry.Gather()
	Expect(err).ToNot(HaveOccurred())
	var gauges []capacityReservationGauge
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			if labels["nodeclass"] != nodeClassName {
				continue
			}
			gauges = append(gauges, capacityReservationGauge{labels: labels, value: metric.GetGauge().GetValue()})
		}
	}
	return gauges
}
