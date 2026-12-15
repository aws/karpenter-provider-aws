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

package capacityreservation

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/aws"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/common"
)

var Env *aws.Environment
var NodeClass *v1.EC2NodeClass
var NodePool *karpv1.NodePool

const migrationTimeout = 8 * time.Minute

//nolint:gocyclo
func RegisterTests() bool {
	return Describe("Capacity Reservation Migration", Label("needs:capacity-reservation"), func() {
		var selectorTag string
		var reservations []string
		// setMigration turns the ReservedCapacityMigration gate on or off, keeping every other AWS feature gate.
		setMigration := func(enabled bool) {
			GinkgoHelper()
			gates, _ := lo.Find(Env.ExpectSettings(), func(v corev1.EnvVar) bool { return v.Name == "AWS_FEATURE_GATES" })
			kept := lo.Reject(strings.Split(gates.Value, ","), func(g string, _ int) bool {
				return g == "" || strings.HasPrefix(g, "ReservedCapacityMigration=")
			})
			Env.ExpectSettingsOverridden(corev1.EnvVar{Name: "AWS_FEATURE_GATES", Value: strings.Join(append(kept, fmt.Sprintf("ReservedCapacityMigration=%t", enabled)), ",")})
		}
		BeforeEach(func() {
			setMigration(true)
			// Select reservations by a tag no reservation has yet, so nodes launch on-demand with preference none and a
			// reservation only becomes eligible once the test tags it.
			selectorTag = fmt.Sprintf("odcr-migration-%s", uuid.NewString()[:8])
			NodeClass.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{Tags: map[string]string{"karpenter-e2e-selector": selectorTag}}}
			NodePool.Spec.Template.Spec.Requirements = append(lo.Reject(NodePool.Spec.Template.Spec.Requirements, func(r karpv1.NodeSelectorRequirementWithMinValues, _ int) bool {
				return r.Key == karpv1.CapacityTypeLabelKey || r.Key == corev1.LabelOSStable
			}),
				karpv1.NodeSelectorRequirementWithMinValues{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand, karpv1.CapacityTypeReserved}},
				karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
			)
			reservations = nil
		})
		AfterEach(func() {
			for _, id := range reservations {
				_, _ = Env.EC2API.CancelCapacityReservation(Env.Context, &ec2.CancelCapacityReservationInput{CapacityReservationId: lo.ToPtr(id)})
			}
		})
		createReservation := func() aws.CapacityReservation {
			GinkgoHelper()
			cr := Env.ExpectCapacityReservationCreated(1)
			reservations = append(reservations, cr.ID)
			return cr
		}
		selectReservation := func(id string) {
			GinkgoHelper()
			_, err := Env.EC2API.CreateTags(Env.Context, &ec2.CreateTagsInput{
				Resources: []string{id},
				Tags:      []ec2types.Tag{{Key: lo.ToPtr("karpenter-e2e-selector"), Value: lo.ToPtr(selectorTag)}},
			})
			Expect(err).ToNot(HaveOccurred())
		}
		eventuallySelected := func(id string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				nc := &v1.EC2NodeClass{}
				g.Expect(Env.Client.Get(Env.Context, client.ObjectKeyFromObject(NodeClass), nc)).To(Succeed())
				g.Expect(lo.Map(nc.Status.CapacityReservations, func(r v1.CapacityReservation, _ int) string { return r.ID })).To(ContainElement(id))
			}).WithTimeout(3 * time.Minute).Should(Succeed())
		}
		pinnedPod := func(instanceType, zone string, opts coretest.PodOptions) *corev1.Pod {
			opts.NodeRequirements = append(opts.NodeRequirements,
				corev1.NodeSelectorRequirement{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{instanceType}},
				corev1.NodeSelectorRequirement{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{zone}},
			)
			return coretest.Pod(opts)
		}
		// launchOnDemandIn provisions one on-demand node for a pod pinned to an instance type and zone.
		launchOnDemandIn := func(instanceType, zone string, requirements ...corev1.NodeSelectorRequirement) (*corev1.Node, *corev1.Pod) {
			GinkgoHelper()
			pod := pinnedPod(instanceType, zone, coretest.PodOptions{NodeRequirements: requirements})
			Env.ExpectCreated(NodePool, NodeClass, pod)
			Env.EventuallyExpectHealthy(pod)
			node := Env.ExpectCreatedNodeCount("==", 1)[0]
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
			instance := Env.GetInstance(node.Name)
			Expect(instance.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceNone))
			return node, pod
		}
		// launchOnDemand provisions one on-demand node for a pod pinned to the reservation's instance type and zone.
		launchOnDemand := func(cr aws.CapacityReservation, requirements ...corev1.NodeSelectorRequirement) (*corev1.Node, *corev1.Pod) {
			GinkgoHelper()
			return launchOnDemandIn(cr.InstanceType, cr.Zone, requirements...)
		}
		nodeClaimFor := func(node *corev1.Node) *karpv1.NodeClaim {
			GinkgoHelper()
			ncs := &karpv1.NodeClaimList{}
			Expect(Env.Client.List(Env.Context, ncs)).To(Succeed())
			nc, ok := lo.Find(ncs.Items, func(nc karpv1.NodeClaim) bool { return nc.Status.ProviderID == node.Spec.ProviderID })
			Expect(ok).To(BeTrue(), fmt.Sprintf("no NodeClaim for node %s", node.Name))
			return &nc
		}
		// stopIfReplaced ends an Eventually or Consistently as soon as the node or its NodeClaim is deleted or replaced.
		stopIfReplaced := func(node *corev1.Node, nodeClaim *karpv1.NodeClaim) *corev1.Node {
			n := &corev1.Node{}
			if err := Env.Client.Get(Env.Context, client.ObjectKeyFromObject(node), n); err != nil || n.UID != node.UID || n.DeletionTimestamp != nil {
				StopTrying(fmt.Sprintf("node %s was deleted or replaced", node.Name)).Now()
			}
			if nodeClaim != nil {
				nc := &karpv1.NodeClaim{}
				if err := Env.Client.Get(Env.Context, client.ObjectKeyFromObject(nodeClaim), nc); err != nil || nc.UID != nodeClaim.UID || nc.DeletionTimestamp != nil {
					StopTrying(fmt.Sprintf("nodeclaim %s was deleted or replaced", nodeClaim.Name)).Now()
				}
			}
			return n
		}
		eventuallyReservedIn := func(node *corev1.Node, id string) {
			GinkgoHelper()
			nodeClaim := nodeClaimFor(node)
			Eventually(func(g Gomega) {
				n := stopIfReplaced(node, nodeClaim)
				g.Expect(n.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
				g.Expect(n.Labels).To(HaveKeyWithValue(v1.LabelCapacityReservationID, id))
			}).WithTimeout(migrationTimeout).WithPolling(10 * time.Second).Should(Succeed())
		}
		expectSameNodeAndPod := func(node *corev1.Node, pod *corev1.Pod) {
			GinkgoHelper()
			n := &corev1.Node{}
			Expect(Env.Client.Get(Env.Context, client.ObjectKeyFromObject(node), n)).To(Succeed())
			Expect(n.UID).To(Equal(node.UID))
			Expect(n.Status.NodeInfo.BootID).To(Equal(node.Status.NodeInfo.BootID))
			p := &corev1.Pod{}
			Expect(Env.Client.Get(Env.Context, client.ObjectKeyFromObject(pod), p)).To(Succeed())
			Expect(p.UID).To(Equal(pod.UID))
			Expect(p.Spec.NodeName).To(Equal(node.Name))
			Env.ExpectNodeClaimCount("==", 1)
		}
		// consistentlyNotMoved checks the node stays on-demand, untargeted and in place.
		consistentlyNotMoved := func(node *corev1.Node, duration time.Duration) {
			GinkgoHelper()
			Consistently(func(g Gomega) {
				n := stopIfReplaced(node, nil)
				g.Expect(n.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
				instance := Env.GetInstance(node.Name)
				g.Expect(instance.CapacityReservationId).To(BeNil())
				g.Expect(instance.CapacityReservationSpecification.CapacityReservationTarget).To(BeNil())
			}).WithTimeout(duration).WithPolling(20 * time.Second).Should(Succeed())
		}
		// consistentlyStaysReserved checks the node stays in place, covered by the reservation and labeled reserved.
		consistentlyStaysReserved := func(node *corev1.Node, id string, duration time.Duration) {
			GinkgoHelper()
			nodeClaim := nodeClaimFor(node)
			Consistently(func(g Gomega) {
				n := stopIfReplaced(node, nodeClaim)
				g.Expect(n.Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeReserved))
				g.Expect(n.Labels).To(HaveKeyWithValue(v1.LabelCapacityReservationID, id))
				g.Expect(lo.FromPtr(Env.GetInstance(node.Name).CapacityReservationId)).To(Equal(id))
			}).WithTimeout(duration).WithPolling(20 * time.Second).Should(Succeed())
		}
		controllerImage := func() string {
			GinkgoHelper()
			d := &appsv1.Deployment{}
			Expect(Env.Client.Get(Env.Context, types.NamespacedName{Namespace: "kube-system", Name: "karpenter"}, d)).To(Succeed())
			return d.Spec.Template.Spec.Containers[0].Image
		}
		setControllerImage := func(image string) {
			GinkgoHelper()
			Env.RequireInClusterController("changing the controller image")
			d := &appsv1.Deployment{}
			Expect(Env.Client.Get(Env.Context, types.NamespacedName{Namespace: "kube-system", Name: "karpenter"}, d)).To(Succeed())
			stored := d.DeepCopy()
			d.Spec.Template.Spec.Containers[0].Image = image
			By(fmt.Sprintf("setting the controller image to %s", image))
			Expect(Env.Client.Patch(Env.Context, d, client.StrategicMergeFrom(stored))).To(Succeed())
			Env.EventuallyExpectKarpenterRestarted()
		}
		// migrationMetric sums a capacity reservation migration metric over the series that match the labels.
		migrationMetric := func(name string, labels map[string]string) float64 {
			GinkgoHelper()
			return lo.SumBy(Env.ExpectPodMetrics(), func(m common.PrometheusMetric) float64 {
				if m.Name != "karpenter_capacity_reservation_migration_"+name {
					return 0
				}
				for k, v := range labels {
					if m.Labels[k] != v {
						return 0
					}
				}
				return m.Value
			})
		}

		// watchLabels reads the node every second. Whenever it is labeled reserved in a reservation, EC2 must already have
		// reported the instance covered by that reservation, because labels only follow EC2; a DescribeInstances made right
		// after the read is the check. It returns a function that stops watching, checks that, and returns when the node was
		// first seen labeled reserved in id.
		watchLabels := func(node *corev1.Node, id string) func() time.Time {
			GinkgoHelper()
			instance := Env.GetInstance(node.Name)
			instanceID := lo.FromPtr(instance.InstanceId)
			var mu sync.Mutex
			var firstReserved, firstCovered time.Time
			var violations []string
			// Seed with the current coverage, so a reservation canceled right after this returns still counts as having covered it.
			covering := sets.New[string]()
			if cur := lo.FromPtr(instance.CapacityReservationId); cur != "" {
				covering.Insert(cur)
			}
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				for stopping := false; ; {
					n := &corev1.Node{}
					labelErr := Env.Client.Get(Env.Context, client.ObjectKeyFromObject(node), n)
					now := time.Now()
					out, ec2Err := Env.EC2API.DescribeInstances(Env.Context, &ec2.DescribeInstancesInput{InstanceIds: []string{instanceID}})
					coveredBy := ""
					if ec2Err == nil && len(out.Reservations) == 1 && len(out.Reservations[0].Instances) == 1 {
						coveredBy = lo.FromPtr(out.Reservations[0].Instances[0].CapacityReservationId)
					}
					mu.Lock()
					if coveredBy != "" {
						covering.Insert(coveredBy)
					}
					if coveredBy == id && firstCovered.IsZero() {
						firstCovered = now
					}
					labeled := n.Labels[v1.LabelCapacityReservationID]
					if labelErr == nil && ec2Err == nil && n.Labels[karpv1.CapacityTypeLabelKey] == karpv1.CapacityTypeReserved {
						if labeled == id && firstReserved.IsZero() {
							firstReserved = now
						}
						// A reservation that covered the node before may have just been canceled; demotion catches up.
						if !covering.Has(labeled) {
							violations = append(violations, fmt.Sprintf("%s labeled reserved in %q but EC2 covers it by %q and never reported %q", now.Format(time.RFC3339), labeled, coveredBy, labeled))
						}
					}
					mu.Unlock()
					if stopping {
						return
					}
					select {
					case <-stop:
						stopping = true
					case <-time.After(time.Second):
					}
				}
			}()
			return func() time.Time {
				GinkgoHelper()
				close(stop)
				<-done
				mu.Lock()
				defer mu.Unlock()
				By(fmt.Sprintf("first covered at %s, first labeled reserved at %s", firstCovered.Format(time.RFC3339), firstReserved.Format(time.RFC3339)))
				Expect(violations).To(BeEmpty())
				Expect(firstReserved).ToNot(BeZero())
				Expect(firstCovered).ToNot(BeZero())
				Expect(firstCovered).ToNot(BeTemporally(">", firstReserved))
				return firstReserved
			}
		}
		// One node through the whole lifecycle: not moved with the gate off, moved in place with it on, re-targeted after its
		// reservation is canceled, and kept reserved with the gate off again and after a downgrade. The label watcher checks
		// every second that the node is never labeled reserved before EC2 covers it.
		It("should move a node in place and keep it reserved without migration", func() {
			setMigration(false)
			cr := createReservation()
			node, pod := launchOnDemand(cr)
			selectReservation(cr.ID)
			eventuallySelected(cr.ID)
			consistentlyNotMoved(node, 2*time.Minute)

			By("turning the gate on")
			stopWatching := watchLabels(node, cr.ID)
			setMigration(true)
			eventuallyReservedIn(node, cr.ID)
			stopWatching()
			expectSameNodeAndPod(node, pod)
			instance := Env.GetInstance(node.Name)
			// The shape EC2 reports for a reserved launch, so releases without migration still see the node as reserved.
			Expect(instance.CapacityReservationSpecification.CapacityReservationPreference).To(Equal(ec2types.CapacityReservationPreferenceCapacityReservationsOnly))
			Expect(lo.FromPtr(instance.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)).To(Equal(cr.ID))

			By("canceling the reservation")
			next := Env.ExpectCapacityReservationCreatedIn(cr.InstanceType, cr.Zone, 1).ID
			reservations = append(reservations, next)
			selectReservation(next)
			stopWatching = watchLabels(node, next)
			_, err := Env.EC2API.CancelCapacityReservation(Env.Context, &ec2.CancelCapacityReservationInput{CapacityReservationId: lo.ToPtr(cr.ID)})
			Expect(err).ToNot(HaveOccurred())
			eventuallyReservedIn(node, next)
			stopWatching()
			expectSameNodeAndPod(node, pod)

			By("turning the gate off")
			setMigration(false)
			consistentlyStaysReserved(node, next, 3*time.Minute)

			By("downgrading to a release without migration")
			downgrade := lo.CoalesceOrEmpty(os.Getenv("DOWNGRADE_CONTROLLER_IMAGE"), "public.ecr.aws/karpenter/controller:1.15.3")
			image := controllerImage()
			DeferCleanup(func() {
				if controllerImage() != image {
					setControllerImage(image)
				}
			})
			setControllerImage(downgrade)
			consistentlyStaysReserved(node, next, 3*time.Minute)
			expectSameNodeAndPod(node, pod)
			setControllerImage(image)
		})
		DescribeTable("should not move an on-demand node when no selected reservation fits it", Label("no-fit"),
			func(setup func(cr aws.CapacityReservation) (instanceType, zone string, requirements []corev1.NodeSelectorRequirement), reason string) {
				cr := createReservation()
				instanceType, zone, requirements := setup(cr)
				node, _ := launchOnDemandIn(instanceType, zone, requirements...)
				selectReservation(cr.ID)
				eventuallySelected(cr.ID)
				attempts := migrationMetric("attempts_total", nil)
				consistentlyNotMoved(node, 3*time.Minute)
				Expect(migrationMetric("attempts_total", nil)).To(Equal(attempts))
				ineligible := lo.SliceToMap(lo.Filter(Env.ExpectPodMetrics(), func(m common.PrometheusMetric, _ int) bool {
					return m.Name == "karpenter_capacity_reservation_migration_ineligible"
				}), func(m common.PrometheusMetric) (string, float64) { return m.Labels["reason"], m.Value })
				Expect(ineligible).To(HaveKeyWithValue(reason, BeNumerically(">=", 1)))
			},
			Entry("the NodePool doesn't allow reserved", func(cr aws.CapacityReservation) (string, string, []corev1.NodeSelectorRequirement) {
				NodePool.Spec.Template.Spec.Requirements = append(lo.Reject(NodePool.Spec.Template.Spec.Requirements, func(r karpv1.NodeSelectorRequirementWithMinValues, _ int) bool {
					return r.Key == karpv1.CapacityTypeLabelKey
				}), karpv1.NodeSelectorRequirementWithMinValues{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}})
				return cr.InstanceType, cr.Zone, nil
			}, "nodepool_incompatible"),
			Entry("a pod excludes the reservation", func(cr aws.CapacityReservation) (string, string, []corev1.NodeSelectorRequirement) {
				return cr.InstanceType, cr.Zone, []corev1.NodeSelectorRequirement{{Key: v1.LabelCapacityReservationID, Operator: corev1.NodeSelectorOpNotIn, Values: []string{cr.ID}}}
			}, "pod_incompatible"),
		)
		// Another tool fills the reservation the node would move into first. The node must move into the other selected
		// reservation, and never be queued behind the full one.
		It("should move a node into the next selected reservation when the preferred one is filled", Label("fallback"), func() {
			preferred := createReservation()
			next := Env.ExpectCapacityReservationCreatedEndingAt(preferred.InstanceType, preferred.Zone, 1, time.Now().Add(6*time.Hour))
			reservations = append(reservations, next.ID)
			node, pod := launchOnDemand(preferred)
			// A pod that requires on-demand keeps the node from moving until the preferred reservation is full.
			blocker := coretest.Pod(coretest.PodOptions{
				NodeSelector:     map[string]string{corev1.LabelHostname: node.Labels[corev1.LabelHostname]},
				NodeRequirements: []corev1.NodeSelectorRequirement{{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.CapacityTypeOnDemand}}},
			})
			Env.ExpectCreated(blocker)
			Env.EventuallyExpectHealthy(blocker)
			selectReservation(preferred.ID)
			selectReservation(next.ID)
			eventuallySelected(preferred.ID)
			eventuallySelected(next.ID)
			consistentlyNotMoved(node, time.Minute)

			fillers := Env.ExpectCapacityReservationFilled(preferred, Env.GetInstance(node.Name))
			DeferCleanup(func() {
				_, _ = Env.EC2API.TerminateInstances(Env.Context, &ec2.TerminateInstancesInput{InstanceIds: fillers})
			})
			stopWatching := watchLabels(node, next.ID)
			Env.ExpectDeleted(blocker)
			eventuallyReservedIn(node, next.ID)
			stopWatching()
			expectSameNodeAndPod(node, pod)
			instance := Env.GetInstance(node.Name)
			Expect(lo.FromPtr(instance.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId)).To(Equal(next.ID))
		})
		// Changes the controller's IAM policy, so run it on its own and last.
		It("should tell the customer, move nothing and never relabel when the controller can't modify instances", Label("missing-iam"), func() {
			const action = "ec2:ModifyInstanceCapacityReservationAttributes"
			const message = "Missing permission ec2:ModifyInstanceCapacityReservationAttributes, can't move nodes into capacity reservations"
			roleName := os.Getenv("CONTROLLER_ROLE_NAME")
			if roleName == "" {
				roleName = fmt.Sprintf("karpenter-irsa-%s", Env.ClusterName)
			}
			if _, err := Env.IAMAPI.GetRole(Env.Context, &iam.GetRoleInput{RoleName: lo.ToPtr(roleName)}); err != nil {
				Skip(fmt.Sprintf("controller role %s not found: %s", roleName, err))
			}
			const denyPolicy = "e2e-deny-capacity-reservation-migration"
			deny := lo.Must(json.Marshal(map[string]any{
				"Version":   "2012-10-17",
				"Statement": []map[string]any{{"Effect": "Deny", "Action": action, "Resource": "*"}},
			}))
			_, err := Env.IAMAPI.PutRolePolicy(Env.Context, &iam.PutRolePolicyInput{
				RoleName: lo.ToPtr(roleName), PolicyName: lo.ToPtr(denyPolicy), PolicyDocument: lo.ToPtr(string(deny)),
			})
			Expect(err).ToNot(HaveOccurred())
			removed := time.Now()
			By(fmt.Sprintf("denied %s on %s with inline policy %s", action, roleName, denyPolicy))
			restored := false
			restore := func() {
				GinkgoHelper()
				_, err := Env.IAMAPI.DeleteRolePolicy(Env.Context, &iam.DeleteRolePolicyInput{RoleName: lo.ToPtr(roleName), PolicyName: lo.ToPtr(denyPolicy)})
				Expect(err).ToNot(HaveOccurred())
				_, err = Env.IAMAPI.GetRolePolicy(Env.Context, &iam.GetRolePolicyInput{RoleName: lo.ToPtr(roleName), PolicyName: lo.ToPtr(denyPolicy)})
				Expect(err).To(HaveOccurred())
				By(fmt.Sprintf("deleted inline policy %s from %s", denyPolicy, roleName))
				restored = true
			}
			DeferCleanup(func() {
				if !restored {
					restore()
				}
			})

			cr := createReservation()
			node, _ := launchOnDemand(cr)
			// IAM took about 150 s to deny the action in earlier runs, and 220 s in one.
			time.Sleep(time.Until(removed.Add(300 * time.Second)))
			// Without the permission the node must never be labeled reserved.
			var mu sync.Mutex
			seen := sets.New[string]()
			stop := make(chan struct{})
			watched := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(watched)
				for {
					n := &corev1.Node{}
					if err := Env.Client.Get(Env.Context, client.ObjectKeyFromObject(node), n); err == nil {
						mu.Lock()
						seen.Insert(n.Labels[karpv1.CapacityTypeLabelKey])
						mu.Unlock()
					}
					select {
					case <-stop:
						return
					case <-time.After(time.Second):
					}
				}
			}()
			stopWatching := func() {
				GinkgoHelper()
				close(stop)
				<-watched
				mu.Lock()
				defer mu.Unlock()
				By(fmt.Sprintf("capacity-type labels seen while the permission was missing: %v", sets.List(seen)))
				Expect(sets.List(seen)).To(Equal([]string{karpv1.CapacityTypeOnDemand}))
			}
			selectReservation(cr.ID)
			Eventually(func(g Gomega) {
				events := &corev1.EventList{}
				g.Expect(Env.Client.List(Env.Context, events)).To(Succeed())
				warned := lo.FilterMap(events.Items, func(e corev1.Event, _ int) (string, bool) {
					return e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name, e.Type == corev1.EventTypeWarning &&
						e.Reason == "CapacityReservationMigrationFailed" && e.Message == message
				})
				g.Expect(warned).To(ContainElement("EC2NodeClass/" + NodeClass.Name))
			}).WithTimeout(migrationTimeout).WithPolling(10 * time.Second).Should(Succeed())
			consistentlyNotMoved(node, 3*time.Minute)
			stopWatching()

			// The node is retried 5 minutes after each denied call, so it moves once the permission is back.
			restore()
			eventuallyReservedIn(node, cr.ID)
		})
	})
}
