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

package rootvolume

import (
	"context"
	"errors"
	"time"

	"github.com/awslabs/operatorpkg/reasonable"
	"github.com/samber/lo"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	"sigs.k8s.io/karpenter/pkg/utils/nodeclaim"

	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awscloudprovider "github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	cloudproviderevents "github.com/aws/karpenter-provider-aws/pkg/cloudprovider/events"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const PollInterval = 10 * time.Second

// StuckPollInterval is how often a task is read once it is stuck. The node no longer waits on it, so slow reads only
// record the image of a swap that finishes late.
const StuckPollInterval = 15 * time.Minute

// ImageIDWindow is how long after a reboot ends its task is still read, so status.imageID is set from a swap that
// finished after the node rejoined. Drift reading the task can clear the Drifted condition before that. It matches the
// task cache's expiration, so the window's reads come from the entry the reboot left.
const ImageIDWindow = awscache.RootVolumeTasksTTL

// Controller sets status.imageID from Karpenter's replace root volume task, since a swap changes the image without a
// relaunch. It also fails a reboot as soon as its task is failing-detached, about 30 minutes before EC2 fails it,
// because the instance is unreachable from then on. It polls a task that is still unfinished
// awscloudprovider.RootVolumeTaskStuckTimeout after the reboot ended only every StuckPollInterval.
type Controller struct {
	kubeClient    client.Client
	cloudProvider cloudprovider.CloudProvider
	clk           clock.Clock
	recorder      events.Recorder
	provider      rootvolume.Provider
}

func NewController(kubeClient client.Client, cloudProvider cloudprovider.CloudProvider, clk clock.Clock, recorder events.Recorder, provider rootvolume.Provider) *Controller {
	return &Controller{
		kubeClient:    kubeClient,
		cloudProvider: cloudProvider,
		clk:           clk,
		recorder:      recorder,
		provider:      provider,
	}
}

func (c *Controller) Reconcile(ctx context.Context, nodeClaim *karpv1.NodeClaim) (reconcile.Result, error) {
	ctx = injection.WithControllerName(ctx, "nodeclaim.rootvolume")
	// Requeues bypass the predicate and only come from this controller's own polls, so they only need a NodeClaim that
	// still has an instance and has rebooted. A stuck task is polled past ImageIDWindow, since drift can clear the
	// Drifted condition from a swap that finishes late before status.imageID records it.
	if !polled(nodeClaim) {
		return reconcile.Result{}, nil
	}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("Node", klog.KRef("", nodeClaim.Status.NodeName), "provider-id", nodeClaim.Status.ProviderID))
	id, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID)
	if err != nil {
		// We don't throw an error here since we don't want to retry until the ProviderID has been updated.
		log.FromContext(ctx).Error(err, "failed parsing instance id")
		return reconcile.Result{}, nil
	}
	task, err := c.latestTask(ctx, id)
	if err != nil {
		// While describe is denied nothing can be learned from the task, and drift replaces the node instead.
		return reconcile.Result{}, lo.Ternary(errors.Is(err, rootvolume.ErrDescribeDenied), nil, err)
	}
	if task == nil {
		return reconcile.Result{}, nil
	}
	if detachedWhileRebooting(nodeClaim, task) {
		return reconcile.Result{}, c.failReboot(ctx, nodeClaim, task)
	}
	if awscloudprovider.RootVolumeTaskStuck(nodeClaim, task, c.clk.Now()) {
		// Drift treats the task as failed, so a still drifted node is replaced instead of held. Keep reading the task
		// slowly while the node lives, so a swap that finishes after all still has its image recorded.
		c.recorder.Publish(cloudproviderevents.NodeClaimRootVolumeReplacementStuck(nodeClaim, task.ID, string(task.State)))
		log.FromContext(ctx).WithValues("task-id", task.ID, "task-state", task.State, "image-id", task.ImageID).Info("stopped waiting on a replace root volume task that hasn't finished since the reboot ended")
		return reconcile.Result{RequeueAfter: StuckPollInterval}, nil
	}
	if !task.Terminal() {
		return reconcile.Result{RequeueAfter: PollInterval}, nil
	}
	if !task.ImageUnrecorded(nodeClaim.Status.ImageID) {
		return reconcile.Result{}, nil
	}
	stored := nodeClaim.DeepCopy()
	nodeClaim.Status.ImageID = task.ImageID
	// A merge patch without an optimistic lock carries only status.imageID, so it cannot clobber the reboot
	// lifecycle's concurrent condition writes.
	if err := c.kubeClient.Status().Patch(ctx, nodeClaim, client.MergeFrom(stored)); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	log.FromContext(ctx).WithValues("task-id", task.ID, "from-image-id", stored.Status.ImageID, "image-id", task.ImageID).Info("updated nodeclaim image from root volume replacement")
	return reconcile.Result{}, nil
}

// latestTask describes an unfinished task again instead of answering from the cache, which would serve the same copy
// for up to a minute. This poll is what refreshes the cache for drift too.
func (c *Controller) latestTask(ctx context.Context, id string) (*rootvolume.Task, error) {
	task, err := c.provider.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if task == nil || task.Terminal() {
		return task, nil
	}
	return c.provider.Get(ctx, id, rootvolume.SkipCache)
}

// detachedWhileRebooting needs no operation check: a detached root ends the NodeClaim, so the task is this reboot's.
func detachedWhileRebooting(nodeClaim *karpv1.NodeClaim, task *rootvolume.Task) bool {
	return task.Detached() && nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting).IsTrue()
}

// failReboot deletes the NodeClaim, as the reboot lifecycle does when a reboot fails, bounding its termination by the
// reboot's termination grace period.
func (c *Controller) failReboot(ctx context.Context, nodeClaim *karpv1.NodeClaim, task *rootvolume.Task) error {
	if value, ok := nodeClaim.Annotations[karpv1.RebootTerminationGracePeriodAnnotationKey]; ok {
		if tgp, err := time.ParseDuration(value); err == nil && tgp >= 0 {
			if err := nodeclaim.TightenTerminationTimestampAnnotation(ctx, c.kubeClient, nodeClaim, c.clk.Now().Add(tgp)); err != nil {
				return client.IgnoreNotFound(err)
			}
		}
	}
	if err := c.kubeClient.Delete(ctx, nodeClaim, client.Preconditions{ResourceVersion: lo.ToPtr(nodeClaim.ResourceVersion)}); err != nil {
		return client.IgnoreNotFound(err)
	}
	c.recorder.Publish(cloudproviderevents.NodeClaimRootVolumeReplacementDetached(nodeClaim, task.ID))
	log.FromContext(ctx).WithValues("task-id", task.ID, "image-id", task.ImageID).Info("deleting nodeclaim, replace root volume task left the instance without a root volume")
	return nil
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named("nodeclaim.rootvolume").
		For(&karpv1.NodeClaim{}, builder.WithPredicates(nodeclaim.IsManagedPredicateFuncs(c.cloudProvider))).
		WithEventFilter(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return InScope(o.(*karpv1.NodeClaim), c.clk.Now())
		})).
		// Concurrent reconciles let the describe batcher coalesce lookups across NodeClaims
		WithOptions(controller.Options{
			RateLimiter:             reasonable.RateLimiter(),
			MaxConcurrentReconciles: 10,
		}).
		Complete(reconcile.AsReconciler(m.GetClient(), c))
}

// polled reports whether a requeued NodeClaim can still have a task to read.
func polled(nc *karpv1.NodeClaim) bool {
	return nc.DeletionTimestamp.IsZero() && nc.Status.ProviderID != "" && nc.StatusConditions().Get(karpv1.ConditionTypeLaunched).IsTrue() &&
		nc.StatusConditions().Get(karpv1.ConditionTypeRebooting) != nil
}

// InScope includes any reboot that ended within ImageIDWindow, since the reboot lifecycle doesn't record which kind of
// reboot it ran once it ends.
func InScope(nc *karpv1.NodeClaim, now time.Time) bool {
	if !nc.DeletionTimestamp.IsZero() || nc.Status.ProviderID == "" || !nc.StatusConditions().Get(karpv1.ConditionTypeLaunched).IsTrue() {
		return false
	}
	if awscloudprovider.RootVolumeTaskMatters(nc) {
		return true
	}
	rebooting := nc.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	return rebooting != nil && now.Sub(rebooting.LastTransitionTime.Time) < ImageIDWindow
}
