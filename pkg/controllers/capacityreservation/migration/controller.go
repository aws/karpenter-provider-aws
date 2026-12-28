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

package migration

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/awslabs/operatorpkg/singleton"
	"github.com/samber/lo"
	"go.uber.org/multierr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	nodeutils "sigs.k8s.io/karpenter/pkg/utils/node"
	nodeclaimutils "sigs.k8s.io/karpenter/pkg/utils/nodeclaim"
	podutils "sigs.k8s.io/karpenter/pkg/utils/pod"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/capacityreservation"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	pollInterval = time.Minute
	// inFlightRequeue re-reads instances soon after a pass made Modify calls, since EC2 usually covers a moved instance
	// within a few seconds.
	inFlightRequeue = 5 * time.Second
	// grace is how long the controller leaves an instance alone after a Modify call, so DescribeInstances can catch up.
	grace = 5 * time.Minute
	// minRemainingLifetime skips reservations about to end, so a move doesn't flip the node's labels twice.
	minRemainingLifetime = time.Hour
	modifyQPS            = 2
)

// Enabled reports whether the controller runs. Reserved labels and offerings need the core ReservedCapacity gate.
func Enabled(ctx context.Context) bool {
	return options.FromContext(ctx).FeatureGates.ReservedCapacityMigration && coreoptions.FromContext(ctx).FeatureGates.ReservedCapacity
}

type move struct {
	// since is the first pass that saw the node could move, or saw it lost its reservation. Zero while it can't move.
	since    time.Time
	orphaned bool
	issued   time.Time
}

// Controller moves running on-demand and orphaned nodes into capacity reservations their EC2NodeClass selects, with
// ModifyInstanceCapacityReservationAttributes, and relabels a node reserved only once EC2 reports it covered. It only
// touches NodeClaims labeled on-demand; the capacitytype controller still demotes nodes EC2 no longer covers.
type Controller struct {
	clk              clock.Clock
	kubeClient       client.Client
	instanceProvider instance.Provider
	crProvider       capacityreservation.Provider
	recorder         events.Recorder
	limiter          flowcontrol.RateLimiter
	moves            map[string]*move
}

func NewController(clk clock.Clock, kubeClient client.Client, instanceProvider instance.Provider, crProvider capacityreservation.Provider, recorder events.Recorder) *Controller {
	return &Controller{
		clk:              clk,
		kubeClient:       kubeClient,
		instanceProvider: instanceProvider,
		crProvider:       crProvider,
		recorder:         recorder,
		limiter:          flowcontrol.NewTokenBucketRateLimiterWithClock(modifyQPS, 1, clk),
		moves:            map[string]*move{},
	}
}

func (*Controller) Name() string {
	return "capacityreservation.migration"
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(c.Name()).
		WatchesRawSource(singleton.Source()).
		Complete(singleton.AsReconciler(c))
}

type pass struct {
	nodeClasses map[string]*v1.EC2NodeClass
	nodePools   map[string]*karpv1.NodePool
	raw         map[string]map[string]*ec2types.CapacityReservation
	rawErrs     map[string]error
	targets     map[string]lookup
	moves       map[string]*move
	ineligible  map[string]int
	daemonSets  []appsv1.DaemonSet
	listedDS    bool
}

type lookup struct {
	live bool
	err  error
}

type candidate struct {
	nodeClaim    *karpv1.NodeClaim
	instanceID   string
	orphaned     bool
	reservations []*ec2types.CapacityReservation
	move         *move
}

//nolint:gocyclo
func (c *Controller) Reconcile(ctx context.Context) (reconciler.Result, error) {
	ctx = injection.WithControllerName(ctx, c.Name())
	ncs := &karpv1.NodeClaimList{}
	if err := c.kubeClient.List(ctx, ncs); err != nil {
		return reconciler.Result{}, fmt.Errorf("listing nodeclaims, %w", err)
	}
	instances, err := c.instanceProvider.List(ctx)
	if err != nil {
		return reconciler.Result{}, fmt.Errorf("listing instances, %w", err)
	}
	byID := lo.KeyBy(instances, func(i *instance.Instance) string { return i.ID })
	p := &pass{
		nodeClasses: map[string]*v1.EC2NodeClass{},
		nodePools:   map[string]*karpv1.NodePool{},
		raw:         map[string]map[string]*ec2types.CapacityReservation{},
		rawErrs:     map[string]error{},
		targets:     map[string]lookup{},
		moves:       map[string]*move{},
		ineligible:  map[string]int{},
	}
	var candidates []*candidate
	var errs []error
	for i := range ncs.Items {
		nc := &ncs.Items[i]
		capacityType := nc.Labels[karpv1.CapacityTypeLabelKey]
		if (capacityType != karpv1.CapacityTypeOnDemand && capacityType != karpv1.CapacityTypeReserved) || !nc.DeletionTimestamp.IsZero() ||
			!nc.StatusConditions().Get(karpv1.ConditionTypeInitialized).IsTrue() {
			continue
		}
		id, err := utils.ParseInstanceID(nc.Status.ProviderID)
		if err != nil {
			continue
		}
		inst, ok := byID[id]
		if !ok {
			continue
		}
		// The capacitytype controller demotes a node EC2 no longer covers; its orphaned time starts now.
		if capacityType == karpv1.CapacityTypeReserved {
			if inst.CapacityType != karpv1.CapacityTypeReserved {
				p.moves[inst.ID] = lo.Ternary(c.moves[inst.ID] != nil, c.moves[inst.ID], &move{since: c.clk.Now(), orphaned: true})
			}
			continue
		}
		cand, err := c.reconcileNodeClaim(ctx, p, nc, inst)
		if err != nil {
			errs = append(errs, serrors.Wrap(err, "NodeClaim", klog.KObj(nc)))
		}
		if cand != nil {
			candidates = append(candidates, cand)
		}
	}
	c.moves = p.moves
	sort.SliceStable(candidates, func(i, j int) bool {
		ti, tj := candidates[i].nodeClaim.CreationTimestamp, candidates[j].nodeClaim.CreationTimestamp
		if !ti.Equal(&tj) {
			return ti.Before(&tj)
		}
		return candidates[i].nodeClaim.Name < candidates[j].nodeClaim.Name
	})
	issued := c.migrate(ctx, p, candidates)
	for _, reason := range ineligibleReasons {
		MigrationIneligible.Set(float64(p.ineligible[reason]), map[string]string{reasonLabel.Name: reason})
	}
	if len(errs) != 0 {
		if lo.EveryBy(errs, errors.IsConflict) {
			return reconciler.Result{Requeue: true}, nil
		}
		return reconciler.Result{}, multierr.Combine(errs...)
	}
	return reconciler.Result{RequeueAfter: lo.Ternary(issued, inFlightRequeue, pollInterval)}, nil
}

// reconcileNodeClaim relabels a node EC2 covers, and returns the NodeClaim if it may move in this pass.
//
//nolint:gocyclo
func (c *Controller) reconcileNodeClaim(ctx context.Context, p *pass, nc *karpv1.NodeClaim, inst *instance.Instance) (*candidate, error) {
	state := inst.CapacityReservationState
	m := c.moves[inst.ID]
	if inst.CapacityType == karpv1.CapacityTypeReserved {
		// A node re-targeted outside Karpenter keeps upstream's labels.
		if nc.Annotations[v1.AnnotationCapacityReservationMigrated] != state.CoveringID {
			return nil, nil
		}
		return nil, c.relabel(ctx, p, nc, state.CoveringID, m)
	}
	// Covered without capacity-reservations-only, e.g. by an open reservation or a hand re-target; not ours to move.
	if state.CoveringID != "" {
		return nil, nil
	}
	if state.Preference == ec2types.CapacityReservationPreferenceOpen {
		p.ineligible[reasonPreferenceOpen]++
		return nil, nil
	}
	if m != nil && c.clk.Since(m.issued) < grace {
		p.moves[inst.ID] = m
		return nil, nil
	}
	nodeClass, err := c.nodeClass(ctx, p, nc)
	if err != nil || nodeClass == nil || !nodeClass.DeletionTimestamp.IsZero() || len(nodeClass.Status.CapacityReservations) == 0 {
		return nil, err
	}
	raw, err := c.rawReservations(ctx, p, nodeClass)
	if err != nil {
		return nil, err
	}
	// EC2 covers an instance with a live target once a slot frees, and rejects re-targeting it elsewhere, even when the
	// EC2NodeClass no longer selects the target. A target canceled since the reservations were cached still looks live,
	// so the orphaned time starts here too.
	live, err := c.targetLive(ctx, p, raw, state.TargetID)
	if err != nil {
		return nil, err
	}
	if live {
		p.ineligible[reasonWaitingForTarget]++
		p.moves[inst.ID] = lo.Ternary(m != nil, m, &move{since: c.clk.Now(), orphaned: true})
		return nil, nil
	}
	reservations := c.compatibleReservations(nodeClass, raw, inst, state.TargetID)
	if len(reservations) == 0 {
		p.ineligible[reasonNoCompatibleCR]++
		return nil, nil
	}
	nodePool, err := c.nodePool(ctx, p, nc)
	if err != nil || (nodePool != nil && !nodePool.DeletionTimestamp.IsZero()) {
		return nil, err
	}
	// Labels the NodePool rejects would drift the node, so such a move must never happen.
	reservations = lo.Filter(reservations, func(r *ec2types.CapacityReservation, _ int) bool {
		return nodePoolAllows(nodePool, nc, lo.FromPtr(r.CapacityReservationId))
	})
	if len(reservations) == 0 {
		p.ineligible[reasonNodePoolIncompatible]++
		return nil, nil
	}
	node, err := nodeclaimutils.NodeForNodeClaim(ctx, c.kubeClient, nc)
	if err != nil {
		return nil, nodeclaimutils.IgnoreNodeNotFoundError(nodeclaimutils.IgnoreDuplicateNodeError(err))
	}
	if !node.DeletionTimestamp.IsZero() || node.Spec.Unschedulable || !ready(node) ||
		lo.ContainsBy(node.Spec.Taints, func(t corev1.Taint) bool { return t.MatchTaint(&karpv1.DisruptedNoScheduleTaint) }) {
		return nil, nil
	}
	pods, daemonSets, err := c.podsAndDaemonSets(ctx, p, node)
	if err != nil {
		return nil, err
	}
	var reason string
	reservations = lo.Filter(reservations, func(r *ec2types.CapacityReservation, _ int) bool {
		reason = blocker(pods, daemonSets, node, lo.FromPtr(r.CapacityReservationId))
		return reason == ""
	})
	if len(reservations) == 0 {
		p.ineligible[reason]++
		return nil, nil
	}
	return &candidate{nodeClaim: nc, instanceID: inst.ID, orphaned: state.TargetID != "", reservations: reservations, move: m}, nil
}

// migrate re-targets candidates in order, and reports whether it made a Modify call EC2 may have applied.
//
//nolint:gocyclo
func (c *Controller) migrate(ctx context.Context, p *pass, candidates []*candidate) bool {
	issued := false
	for _, cand := range candidates {
		reservations := lo.Filter(cand.reservations, func(r *ec2types.CapacityReservation, _ int) bool {
			return c.crProvider.GetAvailableInstanceCount(lo.FromPtr(r.CapacityReservationId)) > 0
		})
		if len(reservations) == 0 {
			p.ineligible[reasonNoCapacity]++
			continue
		}
		c.limiter.Accept()
		// A failed read ends the pass, so it isn't repeated for every candidate.
		target, err := c.firstWithRoom(ctx, reservations)
		if err != nil {
			log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(cand.nodeClaim)).Error(err, "failed reading capacity reservation availability")
			return issued
		}
		if target == "" {
			p.ineligible[reasonNoCapacity]++
			continue
		}
		logger := log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(cand.nodeClaim), "capacity-reservation-id", target)
		if cand.move == nil || cand.move.since.IsZero() {
			cand.move = &move{since: c.clk.Now(), orphaned: cand.orphaned}
		}
		p.moves[cand.instanceID] = cand.move
		// Recorded before the call, so a restart right after it still relabels the node once EC2 covers it.
		if err := c.annotate(ctx, cand.nodeClaim, target); err != nil {
			logger.Error(err, "failed annotating nodeclaim")
			continue
		}
		err = c.instanceProvider.ModifyCapacityReservationTarget(ctx, cand.instanceID, target)
		if rejected(err) {
			if err := c.unannotate(ctx, cand.nodeClaim); err != nil {
				logger.Error(err, "failed removing annotation from nodeclaim")
			}
		}
		if awserrors.IsRateLimitedError(err) {
			MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: resultThrottled})
			return issued
		}
		cand.move.issued = c.clk.Now()
		if awserrors.IsUnauthorizedOperationError(err) {
			cand.move.since = time.Time{}
			MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: resultUnauthorized})
			c.recorder.Publish(unauthorizedEvent(p.nodeClasses[cand.nodeClaim.Spec.NodeClassRef.Name]))
			logger.Error(err, "missing permission ec2:ModifyInstanceCapacityReservationAttributes")
			return issued
		}
		issued = true
		if err != nil {
			MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: resultError})
			c.recorder.Publish(failedEvent(cand.nodeClaim, target, err))
			logger.Error(err, "failed re-targeting instance at capacity reservation")
			continue
		}
		MigrationAttemptsTotal.Inc(map[string]string{resultLabel.Name: resultSuccess})
		c.crProvider.MarkLaunched(target)
		logger.Info("re-targeted instance at capacity reservation")
	}
	return issued
}

// firstWithRoom re-reads the reservations in order and returns the first that still has a free slot, or "" if none does.
func (c *Controller) firstWithRoom(ctx context.Context, reservations []*ec2types.CapacityReservation) (string, error) {
	for _, r := range reservations {
		id := lo.FromPtr(r.CapacityReservationId)
		room, err := c.hasRoom(ctx, id)
		if err != nil {
			return "", serrors.Wrap(err, "capacity-reservation-id", id)
		}
		if room {
			return id, nil
		}
	}
	return "", nil
}

// hasRoom re-reads id's free count right before a Modify, since EC2 queues a Modify into a full reservation, and another
// cluster, tool or launch may have taken the slot since it was cached.
func (c *Controller) hasRoom(ctx context.Context, id string) (bool, error) {
	available, err := c.crProvider.DescribeAvailableInstanceCount(ctx, id)
	if err != nil {
		return false, err
	}
	// EC2 can lag the moves this pass already made, so a re-read only ever lowers the count.
	if local := c.crProvider.GetAvailableInstanceCount(id); available < local {
		c.crProvider.SetAvailableInstanceCount(id, available)
	}
	return available > 0, nil
}

// rejected reports whether EC2 answered with a 4xx, so it didn't apply the call. A 5xx, throttle or timeout may have.
func rejected(err error) bool {
	re, ok := lo.ErrorsAs[*awshttp.ResponseError](err)
	return ok && re.HTTPStatusCode() >= 400 && re.HTTPStatusCode() < 500 && !awserrors.IsRateLimitedError(err)
}

func (c *Controller) unannotate(ctx context.Context, nc *karpv1.NodeClaim) error {
	stored := nc.DeepCopy()
	delete(nc.Annotations, v1.AnnotationCapacityReservationMigrated)
	return client.IgnoreNotFound(c.kubeClient.Patch(ctx, nc, client.MergeFrom(stored)))
}

func (c *Controller) annotate(ctx context.Context, nc *karpv1.NodeClaim, id string) error {
	if nc.Annotations[v1.AnnotationCapacityReservationMigrated] == id {
		return nil
	}
	stored := nc.DeepCopy()
	nc.Annotations = lo.Assign(nc.Annotations, map[string]string{v1.AnnotationCapacityReservationMigrated: id})
	return c.kubeClient.Patch(ctx, nc, client.MergeFrom(stored))
}

// relabel labels a node EC2 covers reserved in id, if the EC2NodeClass selects id and the NodePool allows the labels.
// Pods don't block it: the instance is already billed against the reservation, so the labels say so.
func (c *Controller) relabel(ctx context.Context, p *pass, nc *karpv1.NodeClaim, id string, m *move) error {
	nodeClass, err := c.nodeClass(ctx, p, nc)
	if err != nil {
		return err
	}
	nodePool, err := c.nodePool(ctx, p, nc)
	if err != nil {
		return err
	}
	if !adoptable(nodeClass, id) || !nodePoolAllows(nodePool, nc, id) {
		return nil
	}
	nodes, err := nodeclaimutils.AllNodesForNodeClaim(ctx, c.kubeClient, nc)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if !node.DeletionTimestamp.IsZero() {
			continue
		}
		stored := node.DeepCopy()
		node.Labels = lo.Assign(node.Labels, reservedLabels(id))
		if err := c.kubeClient.Patch(ctx, node, client.MergeFrom(stored)); client.IgnoreNotFound(err) != nil {
			return serrors.Wrap(fmt.Errorf("patching node, %w", err), "Node", klog.KObj(node))
		}
	}
	// The annotation stays while EC2 covers the instance, so a demotion from a stale read is relabeled on the next pass.
	stored := nc.DeepCopy()
	nc.Labels = lo.Assign(nc.Labels, reservedLabels(id))
	if err := c.kubeClient.Patch(ctx, nc, client.MergeFrom(stored)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("patching nodeclaim, %w", err)
	}
	c.recorder.Publish(completedEvent(nc, id))
	c.observeCoverage(m)
	log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(nc), "capacity-reservation-id", id).Info("relabeled node reserved")
	return nil
}

func (c *Controller) observeCoverage(m *move) {
	if m == nil || m.since.IsZero() {
		return
	}
	MigrationCoverageDurationSeconds.Observe(c.clk.Since(m.since).Seconds(), map[string]string{caseLabel.Name: lo.Ternary(m.orphaned, caseOrphaned, caseOnDemand)})
}

// ready reports whether the node's kubelet reports Ready. A node that isn't is likely to be repaired or replaced.
func ready(node *corev1.Node) bool {
	return lo.ContainsBy(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

func adoptable(nodeClass *v1.EC2NodeClass, id string) bool {
	return nodeClass != nil && lo.ContainsBy(nodeClass.Status.CapacityReservations, func(cr v1.CapacityReservation) bool {
		return cr.ID == id && cr.ReservationType == v1.CapacityReservationTypeDefault && !cr.Interruptible
	})
}

func reservedLabels(id string) map[string]string {
	return map[string]string{
		karpv1.CapacityTypeLabelKey:              karpv1.CapacityTypeReserved,
		cloudprovider.ReservationIDLabel:         id,
		v1.LabelCapacityReservationType:          string(v1.CapacityReservationTypeDefault),
		v1.LabelCapacityReservationInterruptible: strconv.FormatBool(false),
	}
}

// nodePoolAllows runs the same check as core requirements drift, so relabeling can't drift the node.
func nodePoolAllows(nodePool *karpv1.NodePool, nc *karpv1.NodeClaim, id string) bool {
	if nodePool == nil {
		return false
	}
	reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodePool.Spec.Template.Spec.Requirements...)
	return scheduling.NewLabelRequirements(lo.Assign(nc.Labels, reservedLabels(id))).Compatible(reqs) == nil
}

// blocker returns why labeling the node reserved in id would change which pods run on it, or "" if it wouldn't. A pod
// whose required node affinity stops matching is rejected by kubelet on its next restart; a DaemonSet pod is deleted at
// once, so it arrives as its DaemonSet's template. A DaemonSet that starts matching, and tolerates the node's taints,
// schedules a pod the node may have no room for, and that pod can preempt workloads.
// node.kubernetes.io taints don't count, since the DaemonSet controller tolerates them itself.
func blocker(pods []*corev1.Pod, daemonSets []appsv1.DaemonSet, node *corev1.Node, id string) string {
	reserved := &corev1.Node{ObjectMeta: node.ObjectMeta}
	reserved.Labels = lo.Assign(node.Labels, reservedLabels(id))
	if !lo.EveryBy(pods, func(pod *corev1.Pod) bool {
		if podutils.IsOwnedByNode(pod) || podutils.IsTerminal(pod) {
			return true
		}
		ok, err := nodeaffinity.GetRequiredNodeAffinity(pod).Match(reserved)
		return err == nil && ok
	}) {
		return reasonPodIncompatible
	}
	taints := scheduling.Taints(lo.Filter(node.Spec.Taints, func(t corev1.Taint, _ int) bool {
		return t.Effect != corev1.TaintEffectPreferNoSchedule && !strings.HasPrefix(t.Key, "node.kubernetes.io/")
	}))
	if lo.SomeBy(daemonSets, func(ds appsv1.DaemonSet) bool {
		template := &corev1.Pod{Spec: ds.Spec.Template.Spec}
		if taints.ToleratesPod(template) != nil {
			return false
		}
		before, err := nodeaffinity.GetRequiredNodeAffinity(template).Match(node)
		after, errAfter := nodeaffinity.GetRequiredNodeAffinity(template).Match(reserved)
		return err == nil && errAfter == nil && !before && after
	}) {
		return reasonDaemonSetIncompatible
	}
	return ""
}

// podsAndDaemonSets returns the node's pods, with DaemonSet pods swapped for their templates, and the cluster's
// DaemonSets, listed once per pass.
func (c *Controller) podsAndDaemonSets(ctx context.Context, p *pass, node *corev1.Node) ([]*corev1.Pod, []appsv1.DaemonSet, error) {
	pods, err := nodeutils.GetPods(ctx, c.kubeClient, node.Name)
	if err != nil {
		return nil, nil, err
	}
	if pods, err = c.daemonSetTemplates(ctx, pods); err != nil {
		return nil, nil, err
	}
	if !p.listedDS {
		list := &appsv1.DaemonSetList{}
		if err := c.kubeClient.List(ctx, list); err != nil {
			return nil, nil, fmt.Errorf("listing daemonsets, %w", err)
		}
		p.daemonSets, p.listedDS = list.Items, true
	}
	return pods, p.daemonSets, nil
}

// daemonSetTemplates swaps each DaemonSet pod for its DaemonSet's pod template. The DaemonSet controller replaces a pod's
// required node affinity with the node's name, and deletes the pod once the template's affinity stops matching the node.
func (c *Controller) daemonSetTemplates(ctx context.Context, pods []*corev1.Pod) ([]*corev1.Pod, error) {
	out := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		owner := metav1.GetControllerOf(pod)
		if !podutils.IsOwnedByDaemonSet(pod) || owner == nil {
			out = append(out, pod)
			continue
		}
		ds := &appsv1.DaemonSet{}
		if err := c.kubeClient.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: owner.Name}, ds); err != nil {
			if errors.IsNotFound(err) {
				out = append(out, pod)
				continue
			}
			return nil, fmt.Errorf("getting daemonset, %w", err)
		}
		out = append(out, &corev1.Pod{ObjectMeta: pod.ObjectMeta, Spec: ds.Spec.Template.Spec, Status: pod.Status})
	}
	return out, nil
}

// compatibleReservations returns the reservations, other than source, that EC2 can cover the instance with.
func (c *Controller) compatibleReservations(nodeClass *v1.EC2NodeClass, raw map[string]*ec2types.CapacityReservation, inst *instance.Instance, source string) []*ec2types.CapacityReservation {
	out := lo.Filter(lo.Values(raw), func(r *ec2types.CapacityReservation, _ int) bool {
		id := lo.FromPtr(r.CapacityReservationId)
		// EC2 doesn't validate placement group or Outpost on Modify, so such a target might never cover the instance.
		return id != source && adoptable(nodeClass, id) &&
			lo.FromPtr(r.InstanceType) == string(inst.Type) && lo.FromPtr(r.AvailabilityZone) == inst.Zone &&
			string(r.InstancePlatform) == inst.CapacityReservationState.Platform && string(r.Tenancy) == inst.Tenancy &&
			r.PlacementGroupArn == nil && r.OutpostArn == nil &&
			(r.EndDate == nil || r.EndDate.After(c.clk.Now().Add(minRemainingLifetime)))
	})
	sort.Slice(out, func(i, j int) bool { return longerLived(out[i], out[j]) })
	return out
}

// longerLived orders reservations by end date, latest first and no end date before any, then by ID, so a moved node
// isn't orphaned again soon.
func longerLived(a, b *ec2types.CapacityReservation) bool {
	if (a.EndDate == nil) != (b.EndDate == nil) {
		return a.EndDate == nil
	}
	if a.EndDate != nil && !a.EndDate.Equal(*b.EndDate) {
		return a.EndDate.After(*b.EndDate)
	}
	return lo.FromPtr(a.CapacityReservationId) < lo.FromPtr(b.CapacityReservationId)
}

func (c *Controller) rawReservations(ctx context.Context, p *pass, nodeClass *v1.EC2NodeClass) (map[string]*ec2types.CapacityReservation, error) {
	if raw, ok := p.raw[nodeClass.Name]; ok {
		return raw, nil
	}
	// A failed List, e.g. throttled, isn't repeated for every NodeClaim of the EC2NodeClass in this pass.
	if err, ok := p.rawErrs[nodeClass.Name]; ok {
		return nil, err
	}
	reservations, err := c.crProvider.List(ctx, nodeClass.Spec.CapacityReservationSelectorTerms...)
	if err != nil {
		p.rawErrs[nodeClass.Name] = fmt.Errorf("listing capacity reservations, %w", err)
		return nil, p.rawErrs[nodeClass.Name]
	}
	p.raw[nodeClass.Name] = lo.KeyBy(reservations, func(r *ec2types.CapacityReservation) string { return lo.FromPtr(r.CapacityReservationId) })
	return p.raw[nodeClass.Name], nil
}

// targetLive reports whether EC2 still holds id active. A target the EC2NodeClass no longer selects is looked up by ID,
// once per pass.
func (c *Controller) targetLive(ctx context.Context, p *pass, raw map[string]*ec2types.CapacityReservation, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	if _, ok := raw[id]; ok {
		return true, nil
	}
	if l, ok := p.targets[id]; ok {
		return l.live, l.err
	}
	reservations, err := c.crProvider.List(ctx, v1.CapacityReservationSelectorTerm{ID: id})
	if err != nil {
		err = fmt.Errorf("getting capacity reservation target, %w", err)
	}
	p.targets[id] = lookup{live: len(reservations) != 0, err: err}
	return p.targets[id].live, err
}

func (c *Controller) nodeClass(ctx context.Context, p *pass, nc *karpv1.NodeClaim) (*v1.EC2NodeClass, error) {
	name := nc.Spec.NodeClassRef.Name
	if nodeClass, ok := p.nodeClasses[name]; ok {
		return nodeClass, nil
	}
	nodeClass := &v1.EC2NodeClass{}
	if err := c.kubeClient.Get(ctx, types.NamespacedName{Name: name}, nodeClass); err != nil {
		if errors.IsNotFound(err) {
			p.nodeClasses[name] = nil
			return nil, nil
		}
		return nil, fmt.Errorf("getting ec2nodeclass, %w", err)
	}
	p.nodeClasses[name] = nodeClass
	return nodeClass, nil
}

func (c *Controller) nodePool(ctx context.Context, p *pass, nc *karpv1.NodeClaim) (*karpv1.NodePool, error) {
	name, ok := nc.Labels[karpv1.NodePoolLabelKey]
	if !ok {
		return nil, nil
	}
	if nodePool, ok := p.nodePools[name]; ok {
		return nodePool, nil
	}
	nodePool := &karpv1.NodePool{}
	if err := c.kubeClient.Get(ctx, types.NamespacedName{Name: name}, nodePool); err != nil {
		if errors.IsNotFound(err) {
			p.nodePools[name] = nil
			return nil, nil
		}
		return nil, fmt.Errorf("getting nodepool, %w", err)
	}
	p.nodePools[name] = nodePool
	return nodePool, nil
}
