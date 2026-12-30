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

package migration_test

import (
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/capacityreservation/migration"
	"github.com/aws/karpenter-provider-aws/pkg/fake"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Migration", func() {
	BeforeEach(func() {
		setReservations(reservation("cr-1", 5))
	})

	DescribeTable("should run only with both feature gates on",
		func(reservedCapacity, migrationGate, want bool) {
			Expect(migration.Enabled(gates(reservedCapacity, migrationGate))).To(Equal(want))
		},
		Entry("both on", true, true, true),
		Entry("migration off", true, false, false),
		Entry("ReservedCapacity off", false, true, false),
		Entry("both off", false, false, false),
	)

	type outcome struct {
		capacityType  string
		reservationID string
		modifies      int
	}
	onDemand := outcome{capacityType: karpv1.CapacityTypeOnDemand}
	reservedIn := func(modifies int) outcome {
		return outcome{capacityType: karpv1.CapacityTypeReserved, reservationID: "cr-1", modifies: modifies}
	}
	expectOutcome := func(nc *karpv1.NodeClaim, node *corev1.Node, want outcome) {
		GinkgoHelper()
		switch want.capacityType {
		case karpv1.CapacityTypeReserved:
			expectReserved(nc, node, want.reservationID)
		case karpv1.CapacityTypeSpot:
			for _, labels := range capacityLabels(nc, node) {
				Expect(labels).To(Equal(map[string]string{karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeSpot}))
			}
		default:
			expectOnDemand(nc, node)
		}
		Expect(modifyCalls()).To(Equal(want.modifies))
	}
	// Each row runs with the migration gate off, where the outcome must be upstream's, and on, where only on-demand and
	// orphaned nodes may be moved, and nodes re-targeted by hand keep upstream's labels.
	DescribeTable("should match upstream with the gate off and only move on-demand and orphaned nodes with it on",
		func(gateOff, gateOn outcome, opts ...nodeOpts) {
			for _, gate := range []bool{false, true} {
				awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Reset()
				awsEnv.EC2API.DescribeInstancesBehavior.Reset()
				awsEnv.EC2API.DescribeCapacityReservationsInputs.Reset()
				nc, node, _ := makeNode(opts...)
				c := gates(true, gate)
				reconcile(c)
				awsEnv.Clock.Step(10 * time.Second)
				reconcile(c)
				if !gate {
					expectOutcome(nc, node, gateOff)
					Expect(awsEnv.EC2API.DescribeInstancesBehavior.Calls()).To(Equal(2))
					Expect(awsEnv.EC2API.DescribeCapacityReservationsInputs.Len()).To(Equal(0))
					Expect(migrationSeries()).To(BeEmpty())
				} else {
					expectOutcome(nc, node, gateOn)
				}
				ExpectDeleted(ctx, env.Client, nc, node)
			}
		},
		Entry("spot", outcome{capacityType: karpv1.CapacityTypeSpot}, outcome{capacityType: karpv1.CapacityTypeSpot}, spot()),
		Entry("on-demand", onDemand, reservedIn(1)),
		Entry("reserved", reservedIn(0), reservedIn(0), targeted("cr-1", true), labeledReserved("cr-1")),
		Entry("re-targeted by hand without a preference and covered", onDemand, onDemand, withSpec("", "cr-1", "cr-1")),
		Entry("labeled reserved, then re-targeted by hand without a preference", onDemand, onDemand, withSpec("", "cr-1", "cr-1"), labeledReserved("cr-1")),
		Entry("open and covered", onDemand, onDemand, withSpec(ec2types.CapacityReservationPreferenceOpen, "", "cr-1")),
		Entry("open and not covered", onDemand, onDemand, withSpec(ec2types.CapacityReservationPreferenceOpen, "", "")),
		Entry("capacity-reservations-only waiting for a slot", onDemand, onDemand, targeted("cr-1", false)),
		Entry("re-targeted by hand with capacity-reservations-only and covered", onDemand, onDemand, targeted("cr-1", true)),
		Entry("orphaned by a canceled reservation", onDemand, reservedIn(1), targeted("cr-gone", false), labeledReserved("cr-gone")),
	)

	It("should leave the node labeled on-demand until EC2 covers it", func() {
		awsEnv.EC2API.ModifyLeavesUncovered.Store(true)
		nc, node, id := makeNode()
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(1))
		Expect(ec2Instance(id).CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceCapacityReservationsOnly))
		for range 7 {
			awsEnv.Clock.Step(time.Minute)
			reconcile(ctx)
			expectOnDemand(nc, node)
		}
		cover(id)
		reconcile(ctx)
		expectReserved(nc, node, "cr-1")
		Expect(ExpectExists(ctx, env.Client, nc).Annotations).To(HaveKeyWithValue(v1.AnnotationCapacityReservationMigrated, "cr-1"))
		ExpectMetricHistogramSampleCountValue("karpenter_capacity_reservation_migration_coverage_duration_seconds", 1, map[string]string{"case": "on_demand"})
		Expect(modifyCalls()).To(Equal(1))
		Expect(recorder.Calls(migration.EventReasonCompleted)).To(Equal(1))
	})
	It("should relabel a node it moved after a restart", func() {
		awsEnv.EC2API.ModifyLeavesUncovered.Store(true)
		nc, node, id := makeNode()
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(1))
		controller = migration.NewController(awsEnv.Clock, env.Client, awsEnv.InstanceProvider, awsEnv.CapacityReservationProvider, recorder)
		cover(id)
		reconcile(ctx)
		expectReserved(nc, node, "cr-1")
		Expect(modifyCalls()).To(Equal(1))
	})
	It("should leave a node with a live full target waiting for its slot", func() {
		setReservations(reservation("cr-1", 0), reservation("cr-2", 5))
		nc, node, _ := makeNode(targeted("cr-1", false))
		for range 2 {
			reconcile(ctx)
		}
		expectOnDemand(nc, node)
		Expect(modifyCalls()).To(Equal(0))
		ExpectMetricGaugeValue(migration.MigrationIneligible, 1, map[string]string{"reason": "waiting_for_target"})
	})
	It("should leave a node waiting in a live target the EC2NodeClass no longer selects", func() {
		setReservations(reservation("cr-1", 0), reservation("cr-2", 5))
		nodeClass.Spec.CapacityReservationSelectorTerms = nodeClass.Spec.CapacityReservationSelectorTerms[1:]
		nodeClass.Status.CapacityReservations = nodeClass.Status.CapacityReservations[1:]
		ExpectApplied(ctx, env.Client, nodeClass)
		nc, node, _ := makeNode(targeted("cr-1", false))
		for range 2 {
			reconcile(ctx)
			awsEnv.Clock.Step(6 * time.Minute)
		}
		expectOnDemand(nc, node)
		Expect(modifyCalls()).To(Equal(0))
	})
	It("should look up a target the EC2NodeClass doesn't select once per pass, even if the lookup fails", func() {
		awsEnv.EC2API.InvalidCapacityReservationIDs.Store("cr-x", "RequestLimitExceeded")
		makeNode(targeted("cr-x", false))
		makeNode(targeted("cr-x", false))
		_, err := controller.Reconcile(ctx)
		Expect(err).To(HaveOccurred())
		Expect(describeCalls("cr-x")).To(Equal(1))
		Expect(modifyCalls()).To(Equal(0))
	})
	It("should list an EC2NodeClass's reservations once per pass, even if the List fails", func() {
		awsEnv.EC2API.InvalidCapacityReservationIDs.Store("cr-1", "RequestLimitExceeded")
		makeNode()
		makeNode()
		_, err := controller.Reconcile(ctx)
		Expect(err).To(HaveOccurred())
		Expect(describeCalls("cr-1")).To(Equal(1))
		Expect(modifyCalls()).To(Equal(0))
	})
	It("should relabel a node it moved again if a stale read demotes it", func() {
		nc, node, _ := makeNode()
		for range 2 {
			ExpectSingletonReconciled(ctx, controller)
		}
		expectReserved(nc, node, "cr-1")
		for _, o := range []client.Object{ExpectExists(ctx, env.Client, nc), ExpectExists(ctx, env.Client, node)} {
			labels := o.GetLabels()
			labels[karpv1.CapacityTypeLabelKey] = karpv1.CapacityTypeOnDemand
			delete(labels, corecloudprovider.ReservationIDLabel)
			delete(labels, v1.LabelCapacityReservationType)
			delete(labels, v1.LabelCapacityReservationInterruptible)
			ExpectApplied(ctx, env.Client, o)
		}
		expectOnDemand(nc, node)
		ExpectSingletonReconciled(ctx, controller)
		expectReserved(nc, node, "cr-1")
		Expect(modifyCalls()).To(Equal(1))
	})
	It("should requeue soon after a Modify call and relabel on the next pass", func() {
		nc, node, _ := makeNode()
		Expect(ExpectSingletonReconciled(ctx, controller).RequeueAfter).To(Equal(5 * time.Second))
		expectOnDemand(nc, node)
		Expect(ExpectSingletonReconciled(ctx, controller).RequeueAfter).To(Equal(time.Minute))
		expectReserved(nc, node, "cr-1")
	})
	It("should not re-target an instance again while DescribeInstances lags the Modify", func() {
		_, _, id := makeNode()
		before := ec2Instance(id)
		ExpectSingletonReconciled(ctx, controller)
		awsEnv.EC2API.Instances.Store(id, before)
		awsEnv.Clock.Step(4 * time.Minute)
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(1))
		awsEnv.Clock.Step(2 * time.Minute)
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(2))
	})
	It("should relabel even if pods that landed during the move require on-demand", func() {
		awsEnv.EC2API.ModifyLeavesUncovered.Store(true)
		nc, node, id := makeNode()
		ExpectSingletonReconciled(ctx, controller)
		pod := coretest.Pod(coretest.PodOptions{NodeName: node.Name, NodeRequirements: []corev1.NodeSelectorRequirement{
			{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}},
		}})
		ExpectApplied(ctx, env.Client, pod)
		cover(id)
		ExpectSingletonReconciled(ctx, controller)
		expectReserved(nc, node, "cr-1")
	})
	It("should leave a covered node labeled on-demand if the NodePool no longer allows reserved", func() {
		awsEnv.EC2API.ModifyLeavesUncovered.Store(true)
		nc, node, id := makeNode()
		ExpectSingletonReconciled(ctx, controller)
		nodePool.Spec.Template.Spec.Requirements[0].Values = []string{karpv1.CapacityTypeOnDemand}
		ExpectApplied(ctx, env.Client, nodePool)
		cover(id)
		for range 2 {
			ExpectSingletonReconciled(ctx, controller)
		}
		expectOnDemand(nc, node)
	})

	It("should demote an orphaned node if no slot is free", func() {
		setReservations(reservation("cr-1", 0))
		nc, node, _ := makeNode(targeted("cr-gone", false), labeledReserved("cr-gone"))
		reconcile(ctx)
		expectOnDemand(nc, node)
		Expect(modifyCalls()).To(Equal(0))
	})
	It("should time coverage by case", func() {
		_, _, _ = makeNode()
		_, _, _ = makeNode(targeted("cr-gone", false), labeledReserved("cr-gone"))
		reconcile(ctx)
		awsEnv.Clock.Step(10 * time.Second)
		reconcile(ctx)
		ExpectMetricHistogramSampleCountValue("karpenter_capacity_reservation_migration_coverage_duration_seconds", 1, map[string]string{"case": "on_demand"})
		ExpectMetricHistogramSampleCountValue("karpenter_capacity_reservation_migration_coverage_duration_seconds", 1, map[string]string{"case": "orphaned"})
	})

	It("should not book more slots than a reservation has free", func() {
		setReservations(reservation("cr-1", 2))
		for range 3 {
			makeNode()
		}
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(2))
		ExpectMetricGaugeValue(migration.MigrationIneligible, 1, map[string]string{"reason": "no_capacity"})
	})
	Context("re-read before each Modify", func() {
		// cache lists the reservations, then has EC2 report crs, as when another cluster takes slots within the cache TTL.
		cache := func(crs ...ec2types.CapacityReservation) {
			GinkgoHelper()
			_, err := awsEnv.CapacityReservationProvider.List(ctx, nodeClass.Spec.CapacityReservationSelectorTerms...)
			Expect(err).ToNot(HaveOccurred())
			awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{CapacityReservations: crs})
		}
		DescribeTable("should not call Modify if the reservation can't take the node any more",
			func(cr ec2types.CapacityReservation) {
				cache(cr)
				makeNode()
				makeNode()
				ExpectSingletonReconciled(ctx, controller)
				Expect(modifyCalls()).To(Equal(0))
				ExpectMetricGaugeValue(migration.MigrationIneligible, 2, map[string]string{"reason": "no_capacity"})
			},
			Entry("filled", reservation("cr-1", 0)),
			Entry("canceled", reservation("cr-1", 5, func(cr *ec2types.CapacityReservation) { cr.State = ec2types.CapacityReservationStateCancelled })),
		)
		It("should try the next reservation in the same pass if the re-read finds the first one full", func() {
			first := reservation("cr-1", 5)
			second := reservation("cr-2", 5, endsIn(10*time.Hour))
			setReservations(first, second)
			cache(reservation("cr-1", 0), second)
			awsEnv.EC2API.DescribeCapacityReservationsInputs.Reset()
			nc, _, _ := makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(describeCalls("cr-1")).To(Equal(1))
			Expect(describeCalls("cr-2")).To(Equal(1))
			Expect(modifyCalls()).To(Equal(1))
			Expect(ExpectExists(ctx, env.Client, nc).Annotations).To(HaveKeyWithValue(v1.AnnotationCapacityReservationMigrated, "cr-2"))
			ExpectMetricGaugeValue(migration.MigrationIneligible, 0, map[string]string{"reason": "no_capacity"})
		})
		It("should not book more slots than are free when the re-read lags its own moves", func() {
			for range 7 {
				makeNode()
			}
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(5))
		})
		It("should end the pass if the re-read fails", func() {
			cache(reservation("cr-1", 5))
			awsEnv.EC2API.DescribeCapacityReservationsInputs.Reset()
			awsEnv.EC2API.InvalidCapacityReservationIDs.Store("cr-1", "RequestLimitExceeded")
			makeNode()
			makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(describeCalls("cr-1")).To(Equal(1))
			Expect(modifyCalls()).To(Equal(0))
		})
	})
	DescribeTable("should pick the longest-lived reservation with a free slot, then by ID",
		func(want string, crs ...ec2types.CapacityReservation) {
			setReservations(crs...)
			type nodeAndClaim struct {
				nc   *karpv1.NodeClaim
				node *corev1.Node
			}
			nodes := lo.Times(3, func(int) nodeAndClaim { nc, node, _ := makeNode(); return nodeAndClaim{nc, node} })
			for range 2 {
				ExpectSingletonReconciled(ctx, controller)
			}
			for _, n := range nodes {
				expectReserved(n.nc, n.node, want)
			}
		},
		Entry("later end date first", "cr-2", reservation("cr-1", 5, endsIn(3*time.Hour)), reservation("cr-2", 5, endsIn(10*time.Hour))),
		Entry("no end date first, then by ID", "cr-4", reservation("cr-1", 5, endsIn(3*time.Hour)), reservation("cr-2", 5, endsIn(10*time.Hour)),
			reservation("cr-3", 0), reservation("cr-5", 5), reservation("cr-4", 5)),
	)
	DescribeTable("should not move a node no compatible reservation can cover",
		func(reason string, mutate func(*ec2types.CapacityReservation), opts ...nodeOpts) {
			setReservations(reservation("cr-1", 5, mutate))
			nc, node, _ := makeNode(opts...)
			if reason == "pod_incompatible" {
				ExpectApplied(ctx, env.Client, coretest.Pod(coretest.PodOptions{NodeName: node.Name, NodeRequirements: []corev1.NodeSelectorRequirement{
					{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}},
				}}))
			}
			if reason == "nodepool_incompatible" {
				nodePool.Spec.Template.Spec.Requirements[0].Values = []string{karpv1.CapacityTypeOnDemand}
				ExpectApplied(ctx, env.Client, nodePool)
			}
			ExpectSingletonReconciled(ctx, controller)
			expectOnDemand(nc, node)
			Expect(modifyCalls()).To(Equal(0))
			ExpectMetricGaugeValue(migration.MigrationIneligible, 1, map[string]string{"reason": reason})
		},
		Entry("another zone", "no_compatible_cr", func(cr *ec2types.CapacityReservation) { cr.AvailabilityZone = lo.ToPtr("test-zone-1b") }),
		Entry("another instance type", "no_compatible_cr", func(cr *ec2types.CapacityReservation) { cr.InstanceType = lo.ToPtr("m5.xlarge") }),
		Entry("another platform", "no_compatible_cr", func(cr *ec2types.CapacityReservation) {
			cr.InstancePlatform = ec2types.CapacityReservationInstancePlatformWindows
		}),
		Entry("dedicated tenancy", "no_compatible_cr", func(cr *ec2types.CapacityReservation) { cr.Tenancy = ec2types.CapacityReservationTenancyDedicated }),
		Entry("a placement group", "no_compatible_cr", func(cr *ec2types.CapacityReservation) { cr.PlacementGroupArn = lo.ToPtr("arn:pg") }),
		Entry("an Outpost", "no_compatible_cr", func(cr *ec2types.CapacityReservation) { cr.OutpostArn = lo.ToPtr("arn:outpost") }),
		Entry("ending within an hour", "no_compatible_cr", func(cr *ec2types.CapacityReservation) { cr.EndDate = lo.ToPtr(time.Now().Add(30 * time.Minute)) }),
		Entry("a capacity block", "no_compatible_cr", func(cr *ec2types.CapacityReservation) {
			cr.ReservationType = ec2types.CapacityReservationTypeCapacityBlock
		}),
		Entry("interruptible", "no_compatible_cr", func(cr *ec2types.CapacityReservation) { cr.Interruptible = lo.ToPtr(true) }),
		Entry("full", "no_capacity", func(cr *ec2types.CapacityReservation) { cr.AvailableInstanceCount = lo.ToPtr[int32](0) }),
		Entry("the NodePool disallows reserved", "nodepool_incompatible", func(*ec2types.CapacityReservation) {}),
		Entry("a pod requires on-demand", "pod_incompatible", func(*ec2types.CapacityReservation) {}),
		Entry("preference open", "preference_open", func(*ec2types.CapacityReservation) {}, withSpec(ec2types.CapacityReservationPreferenceOpen, "", "")),
	)
	It("should not move a node when a DaemonSet's template requires on-demand, even though its pod's affinity names the node", func() {
		setReservations(reservation("cr-1", 5))
		nc, node, _ := makeNode()
		ds := coretest.DaemonSet(coretest.DaemonSetOptions{PodOptions: coretest.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
			{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}},
		}}})
		ExpectApplied(ctx, env.Client, ds)
		pod := coretest.Pod(coretest.PodOptions{
			NodeName: node.Name,
			ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: ds.Name, UID: ds.UID, Controller: lo.ToPtr(true), BlockOwnerDeletion: lo.ToPtr(true),
			}}},
		})
		pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
				{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node.Name}},
			}}},
		}}}
		ExpectApplied(ctx, env.Client, pod)
		ExpectSingletonReconciled(ctx, controller)
		expectOnDemand(nc, node)
		Expect(modifyCalls()).To(Equal(0))
		ExpectMetricGaugeValue(migration.MigrationIneligible, 1, map[string]string{"reason": "pod_incompatible"})
	})
	Context("DaemonSets the reserved labels would start", func() {
		reservedDaemonSet := func(values ...string) {
			GinkgoHelper()
			ExpectApplied(ctx, env.Client, coretest.DaemonSet(coretest.DaemonSetOptions{PodOptions: coretest.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
				{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: values},
			}}}))
		}
		BeforeEach(func() { setReservations(reservation("cr-1", 5)) })
		// A DaemonSet that selects only reserved nodes would start a pod on the node once it's relabeled. The node may not
		// have room for it, and the pod can preempt workloads, so the node isn't moved.
		It("should not move a node a DaemonSet would start running on once it's labeled reserved", func() {
			nc, node, _ := makeNode()
			reservedDaemonSet(karpv1.CapacityTypeReserved)
			ExpectSingletonReconciled(ctx, controller)
			expectOnDemand(nc, node)
			Expect(modifyCalls()).To(Equal(0))
			ExpectMetricGaugeValue(migration.MigrationIneligible, 1, map[string]string{"reason": "daemonset_incompatible"})
		})
		It("should move a node with a taint the DaemonSet that selects reserved nodes doesn't tolerate", func() {
			nc, node, _ := makeNode()
			node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: "dedicated", Value: "batch", Effect: corev1.TaintEffectNoSchedule})
			ExpectApplied(ctx, env.Client, node)
			reservedDaemonSet(karpv1.CapacityTypeReserved)
			ExpectSingletonReconciled(ctx, controller)
			ExpectSingletonReconciled(ctx, controller)
			expectReserved(nc, node, "cr-1")
		})
		It("should not move a node whose only taints are ones the DaemonSet controller tolerates", func() {
			nc, node, _ := makeNode()
			node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule})
			ExpectApplied(ctx, env.Client, node)
			reservedDaemonSet(karpv1.CapacityTypeReserved)
			ExpectSingletonReconciled(ctx, controller)
			expectOnDemand(nc, node)
			Expect(modifyCalls()).To(Equal(0))
		})
		It("should move a node whose DaemonSets match it both on-demand and reserved", func() {
			nc, node, _ := makeNode()
			reservedDaemonSet(karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeReserved)
			ExpectSingletonReconciled(ctx, controller)
			ExpectSingletonReconciled(ctx, controller)
			expectReserved(nc, node, "cr-1")
		})
	})
	DescribeTable("should not move a node whose EC2NodeClass, NodePool or NodeClaim is being deleted",
		func(deleting func(*karpv1.NodeClaim) client.Object) {
			nc, node, _ := makeNode()
			ExpectDeletionTimestampSet(ctx, env.Client, deleting(nc))
			for range 2 {
				ExpectSingletonReconciled(ctx, controller)
			}
			expectOnDemand(nc, node)
			Expect(modifyCalls()).To(Equal(0))
		},
		Entry("EC2NodeClass", func(*karpv1.NodeClaim) client.Object { return nodeClass }),
		Entry("NodePool", func(*karpv1.NodeClaim) client.Object { return nodePool }),
		Entry("NodeClaim", func(nc *karpv1.NodeClaim) client.Object { return nc }),
	)
	DescribeTable("should not move a node that isn't Ready or is cordoned",
		func(mutate func(*corev1.Node)) {
			nc, node, _ := makeNode()
			mutate(node)
			ExpectApplied(ctx, env.Client, node)
			ExpectSingletonReconciled(ctx, controller)
			expectOnDemand(nc, node)
			Expect(modifyCalls()).To(Equal(0))
		},
		Entry("NotReady", func(n *corev1.Node) {
			n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
		}),
		Entry("Ready unknown", func(n *corev1.Node) {
			n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
		}),
		Entry("cordoned", func(n *corev1.Node) { n.Spec.Unschedulable = true }),
	)
	It("should not move a node being disrupted", func() {
		nc, node, _ := makeNode()
		node.Spec.Taints = []corev1.Taint{karpv1.DisruptedNoScheduleTaint}
		ExpectApplied(ctx, env.Client, node)
		ExpectSingletonReconciled(ctx, controller)
		expectOnDemand(nc, node)
		Expect(modifyCalls()).To(Equal(0))
	})

	It("should stop the pass and hold the instance when EC2 denies the call", func() {
		awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(ec2Error("UnauthorizedOperation", 403), fake.MaxCalls(0))
		first, firstNode, _ := makeNode()
		second, secondNode, _ := makeNode()
		for want := 1; want <= 2; want++ {
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(want))
		}
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(2))
		ExpectMetricCounterValue(migration.MigrationAttemptsTotal, 2, map[string]string{"result": "unauthorized"})
		Expect(recorder.Calls(migration.EventReasonFailed)).To(Equal(2))
		for _, e := range recorder.Events() {
			Expect(e.InvolvedObject).To(BeAssignableToTypeOf(&v1.EC2NodeClass{}))
			Expect(e.Type).To(Equal(corev1.EventTypeWarning))
			Expect(e.Message).To(ContainSubstring("ec2:ModifyInstanceCapacityReservationAttributes"))
			Expect(e.DedupeValues).To(Equal([]string{string(nodeClass.UID)}))
			Expect(e.DedupeTimeout).To(Equal(5 * time.Minute))
		}
		expectOnDemand(first, firstNode)
		expectOnDemand(second, secondNode)

		awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Reset()
		awsEnv.Clock.Step(6 * time.Minute)
		for range 2 {
			ExpectSingletonReconciled(ctx, controller)
		}
		expectReserved(first, firstNode, "cr-1")
		expectReserved(second, secondNode, "cr-1")
	})
	It("should not move a node whose NodePool or EC2NodeClass is gone", func() {
		nc, node, _ := makeNode()
		ExpectDeleted(ctx, env.Client, nodePool)
		ExpectSingletonReconciled(ctx, controller)
		ExpectMetricGaugeValue(migration.MigrationIneligible, 1, map[string]string{"reason": "nodepool_incompatible"})
		ExpectDeleted(ctx, env.Client, nodeClass)
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(0))
		expectOnDemand(nc, node)
	})
	It("should not touch a node still labeled reserved", func() {
		nc, node, _ := makeNode(targeted("cr-gone", false), labeledReserved("cr-gone"))
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(0))
		expectReserved(nc, node, "cr-gone")
	})
	It("should stop the pass without holding the instance when EC2 throttles the call", func() {
		awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(ec2Error("RequestLimitExceeded", 503), fake.MaxCalls(1))
		nc, node, _ := makeNode()
		makeNode()
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(1))
		ExpectMetricCounterValue(migration.MigrationAttemptsTotal, 1, map[string]string{"result": "throttled"})
		for range 2 {
			ExpectSingletonReconciled(ctx, controller)
		}
		expectReserved(nc, node, "cr-1")
	})
	It("should hold an instance after any other failure and retry it later", func() {
		awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(ec2Error("InternalError", 500), fake.MaxCalls(1))
		nc, node, _ := makeNode()
		ExpectSingletonReconciled(ctx, controller)
		ExpectMetricCounterValue(migration.MigrationAttemptsTotal, 1, map[string]string{"result": "error"})
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(1))
		awsEnv.Clock.Step(6 * time.Minute)
		for range 2 {
			ExpectSingletonReconciled(ctx, controller)
		}
		expectReserved(nc, node, "cr-1")
	})
	DescribeTable("should warn on the NodeClaim when Modify fails for any reason but a denial or throttle",
		func(err error, code string) {
			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(err, fake.MaxCalls(1))
			nc, _, _ := makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(1))
			if code == "" {
				Expect(recorder.Calls(migration.EventReasonFailed)).To(Equal(0))
				return
			}
			Expect(recorder.Calls(migration.EventReasonFailed)).To(Equal(1))
			e := recorder.Events()[0]
			Expect(e.InvolvedObject.(*karpv1.NodeClaim).Name).To(Equal(nc.Name))
			Expect(e.Type).To(Equal(corev1.EventTypeWarning))
			Expect(e.Message).To(Equal("Failed to re-target instance at capacity reservation cr-1, " + code))
			Expect(e.DedupeValues).To(Equal([]string{string(nc.UID)}))
			Expect(e.DedupeTimeout).To(Equal(5 * time.Minute))
		},
		Entry("incorrect instance state", ec2Error("IncorrectInstanceState", 400), "IncorrectInstanceState"),
		Entry("server error", ec2Error("InternalError", 500), "InternalError"),
		Entry("no response", fmt.Errorf("context deadline exceeded"), "Unknown"),
		Entry("throttled", ec2Error("RequestLimitExceeded", 503), ""),
	)
	// After a call EC2 rejected, a hand re-target to the same reservation keeps upstream's labels. After one EC2 may have
	// applied, the node is relabeled once EC2 covers it.
	DescribeTable("should forget the target only when EC2 rejects the call",
		func(err error, relabeled bool) {
			awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(err, fake.MaxCalls(1))
			nc, node, id := makeNode()
			ExpectSingletonReconciled(ctx, controller)
			Expect(modifyCalls()).To(Equal(1))
			setInstance(id, targeted("cr-1", true).instance)
			ExpectSingletonReconciled(ctx, controller)
			if relabeled {
				expectReserved(nc, node, "cr-1")
				Expect(recorder.Calls(migration.EventReasonCompleted)).To(Equal(1))
			} else {
				expectOnDemand(nc, node)
				Expect(ExpectExists(ctx, env.Client, nc).Annotations).ToNot(HaveKey(v1.AnnotationCapacityReservationMigrated))
				Expect(recorder.Calls(migration.EventReasonCompleted)).To(Equal(0))
			}
		},
		Entry("denied", ec2Error("UnauthorizedOperation", 403), false),
		Entry("incorrect instance state", ec2Error("IncorrectInstanceState", 400), false),
		Entry("server error", ec2Error("InternalError", 500), true),
		Entry("throttled", ec2Error("RequestLimitExceeded", 503), true),
		Entry("no response", fmt.Errorf("context deadline exceeded"), true),
	)
	It("should time an orphan from the first pass that sees EC2 no longer covers it", func() {
		nc, node, _ := makeNode(targeted("cr-gone", false), labeledReserved("cr-gone"))
		ExpectSingletonReconciled(ctx, controller)
		awsEnv.Clock.Step(45 * time.Second)
		reconcile(ctx)
		awsEnv.Clock.Step(5 * time.Second)
		reconcile(ctx)
		expectReserved(nc, node, "cr-1")
		Expect(coverageSeconds("orphaned")).To(BeNumerically("~", 50, 1))
	})
	It("should time an orphan from the first pass that sees it uncovered while its canceled target is still cached", func() {
		setReservations(reservation("cr-gone", 5), reservation("cr-1", 5))
		nc, node, _ := makeNode(targeted("cr-gone", false), labeledReserved("cr-gone"))
		reconcile(ctx)
		expectOnDemand(nc, node)
		Expect(modifyCalls()).To(Equal(0))
		awsEnv.Clock.Step(time.Minute)
		setReservations(reservation("cr-1", 5))
		reconcile(ctx)
		awsEnv.Clock.Step(5 * time.Second)
		reconcile(ctx)
		expectReserved(nc, node, "cr-1")
		Expect(coverageSeconds("orphaned")).To(BeNumerically("~", 65, 1))
	})
	It("should time a denied node from the first call EC2 accepts", func() {
		awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Set(ec2Error("UnauthorizedOperation", 403), fake.MaxCalls(0))
		nc, node, _ := makeNode()
		for range 7 {
			ExpectSingletonReconciled(ctx, controller)
			awsEnv.Clock.Step(6 * time.Minute)
		}
		Expect(modifyCalls()).To(Equal(7))
		awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Error.Reset()
		ExpectSingletonReconciled(ctx, controller)
		awsEnv.Clock.Step(5 * time.Second)
		ExpectSingletonReconciled(ctx, controller)
		expectReserved(nc, node, "cr-1")
		Expect(coverageSeconds("on_demand")).To(BeNumerically("~", 5, 1))
	})
	It("should restart an orphan's time while no slot is free", func() {
		setReservations(reservation("cr-1", 0))
		nc, node, _ := makeNode(targeted("cr-gone", false), labeledReserved("cr-gone"))
		ExpectSingletonReconciled(ctx, controller)
		for range 10 {
			reconcile(ctx)
			awsEnv.Clock.Step(time.Minute)
		}
		expectOnDemand(nc, node)
		setReservations(reservation("cr-1", 5))
		reconcile(ctx)
		awsEnv.Clock.Step(5 * time.Second)
		reconcile(ctx)
		expectReserved(nc, node, "cr-1")
		Expect(coverageSeconds("orphaned")).To(BeNumerically("~", 5, 1))
	})
	It("should call Modify at most 2 times per second", func() {
		setReservations(reservation("cr-1", 20))
		for range 11 {
			makeNode()
		}
		start := awsEnv.Clock.Now()
		ExpectSingletonReconciled(ctx, controller)
		Expect(modifyCalls()).To(Equal(11))
		Expect(awsEnv.Clock.Since(start)).To(BeNumerically(">=", 5*time.Second))
	})
})
