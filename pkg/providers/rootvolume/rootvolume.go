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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/option"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	"github.com/aws/karpenter-provider-aws/pkg/batcher"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	karpopts "github.com/aws/karpenter-provider-aws/pkg/operator/options"
)

// Token returns the client token and TokenTagKey value for an operation. EC2 caps client tokens at 64 characters and
// operation IDs are longer, so the token is the hex SHA-256 of the operation ID.
func Token(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return hex.EncodeToString(sum[:])
}

// ErrDescribeDenied is returned by Get while DescribeReplaceRootVolumeTasks is denied. No swap can be followed to its
// outcome then, so callers replace nodes.
var ErrDescribeDenied = errors.New("not authorized to call ec2:DescribeReplaceRootVolumeTasks")

// ErrDisabled is returned by Replace while root volume replacement is disabled.
var ErrDisabled = errors.New("root volume replacement needs the ReplaceRootVolume AWS feature gate and the InPlaceDrift feature gate")

type options struct {
	SkipCache bool
}

type Options = option.Function[options]

var SkipCache = func(opts *options) {
	opts.SkipCache = true
}

var _ Provider = (*DefaultProvider)(nil)

// enabled is checked by Replace and Get before any EC2 call. They make every task call Karpenter makes, so with either
// the ReplaceRootVolume AWS feature gate or the InPlaceDrift feature gate disabled no task is created or described.
func enabled(ctx context.Context) bool {
	return karpopts.ReplaceRootVolumeEnabled(ctx)
}

type DefaultProvider struct {
	ec2api      sdk.EC2API
	batcher     *batcher.DescribeReplaceRootVolumeTasksBatcher
	clk         clock.Clock
	clusterName string

	// mu serializes writes to an instance's entry. Entries are replaced, never modified, so reads don't take it.
	mu sync.Mutex
	// taskCache maps an instance ID to its latest Karpenter task, a *Task. A nil *Task means the instance was described
	// and has no Karpenter task; a missing key means it hasn't been described since the entry expired or was dropped, so
	// Get describes it.
	taskCache *cache.Cache

	// snapshotMu is held across a snapshot check, so concurrent checks of the same snapshot make one call.
	snapshotMu sync.Mutex
	// snapshotCache maps a snapshot ID to whether the account can create a volume from it.
	snapshotCache *cache.Cache
}

// NewDefaultProvider uses taskCache's default expiration for instances without an unfinished task, and snapshotCache's
// for every snapshot.
func NewDefaultProvider(ctx context.Context, ec2api sdk.EC2API, clk clock.Clock, clusterName string, taskCache, snapshotCache *cache.Cache) *DefaultProvider {
	return &DefaultProvider{
		ec2api:        ec2api,
		batcher:       batcher.NewDescribeReplaceRootVolumeTasksBatcher(ctx, ec2api),
		clk:           clk,
		clusterName:   clusterName,
		taskCache:     taskCache,
		snapshotCache: snapshotCache,
	}
}

// Replace describes nothing first: EC2 answers a retry with the operation's task, and CloudProvider reads the task
// before calling.
func (p *DefaultProvider) Replace(ctx context.Context, instanceID, imageID, operationID string, tags map[string]string) (*Task, error) {
	if !enabled(ctx) {
		return nil, cloudprovider.NewNodeRebootFailedError(fmt.Errorf("replacing root volume, %w", ErrDisabled))
	}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("image-id", imageID, "operation-id", operationID))
	token := Token(operationID)
	out, err := p.ec2api.CreateReplaceRootVolumeTask(ctx, p.createInput(instanceID, imageID, token, tags))
	if err != nil {
		// The entry says this operation has no task. After a timeout or an IdempotentParameterMismatch EC2 may hold one
		// anyway, so the entry is dropped and the next Get describes the instance instead of serving that claim for up
		// to an hour.
		p.taskCache.Delete(instanceID)
		if code, ok := awserrors.IsReplaceRootVolumeRejected(err); ok {
			log.FromContext(ctx).Error(err, "failed replacing root volume")
			if awserrors.IsUnauthorizedOperationError(err) {
				// EC2's message carries the role session ARN and an encoded authorization failure message, which
				// stay in the log above. The NodeClaim's RebootFailed event names only the denied action.
				action := awserrors.DeniedAction(err, "ec2:CreateReplaceRootVolumeTask")
				return nil, cloudprovider.NewNodeRebootFailedError(fmt.Errorf("replacing root volume, %s, %s", UnauthorizedReason(action), UnauthorizedMessage(action)))
			}
			return nil, cloudprovider.NewNodeRebootFailedError(fmt.Errorf("replacing root volume, %s, %w", code, err))
		}
		if awserrors.IsNotFound(err) {
			return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("replacing root volume, %w", err))
		}
		return nil, fmt.Errorf("replacing root volume, %w", err)
	}
	if out.ReplaceRootVolumeTask == nil || aws.ToString(out.ReplaceRootVolumeTask.ReplaceRootVolumeTaskId) == "" {
		return nil, fmt.Errorf("replacing root volume, response has no task")
	}
	task := newTask(*out.ReplaceRootVolumeTask)
	p.update(instanceID, &task, true)
	log.FromContext(ctx).V(1).WithValues("task-id", task.ID, "state", task.State).Info("replacing root volume")
	return &task, nil
}

// createInput is Replace's request. The task carries the instance's tags, so IAM policies can scope it like the
// resources Karpenter launches. The replacement root volume gets the same tags without the token, as the launch tags
// every volume of the instance.
func (p *DefaultProvider) createInput(instanceID, imageID, token string, tags map[string]string) *ec2.CreateReplaceRootVolumeTaskInput {
	volumeTags := lo.Assign(lo.OmitByKeys(tags, []string{TokenTagKey}), map[string]string{
		fmt.Sprintf("kubernetes.io/cluster/%s", p.clusterName): "owned",
	})
	return &ec2.CreateReplaceRootVolumeTaskInput{
		InstanceId: aws.String(instanceID),
		ImageId:    aws.String(imageID),
		// EC2 keeps the old root volume as an available, billed volume unless asked to delete it.
		DeleteReplacedRootVolume: aws.Bool(true),
		ClientToken:              aws.String(token),
		TagSpecifications: []ec2types.TagSpecification{
			{
				ResourceType: ec2types.ResourceTypeReplaceRootVolumeTask,
				Tags:         sortedTags(lo.Assign(volumeTags, map[string]string{TokenTagKey: token})),
			},
			{
				ResourceType: ec2types.ResourceTypeVolume,
				Tags:         sortedTags(volumeTags),
			},
		},
	}
}

func sortedTags(tags map[string]string) []ec2types.Tag {
	keys := lo.Keys(tags)
	sort.Strings(keys)
	return lo.Map(keys, func(k string, _ int) ec2types.Tag {
		return ec2types.Tag{Key: aws.String(k), Value: aws.String(tags[k])}
	})
}

func (p *DefaultProvider) Get(ctx context.Context, instanceID string, opts ...Options) (*Task, error) {
	// describeDeniedKey holds when describe was last denied. No instance ID can collide with it.
	const describeDeniedKey = "describe-denied"
	if !enabled(ctx) {
		return nil, nil
	}
	// Without describe permission a cached task's outcome can't be read, so nothing is answered from the cache either.
	if v, ok := p.taskCache.Get(describeDeniedKey); ok && p.clk.Since(v.(time.Time)) < awscache.RootVolumeDescribeDeniedTTL {
		return nil, fmt.Errorf("getting replace root volume task, %w", ErrDescribeDenied)
	}
	if v, ok := p.taskCache.Get(instanceID); ok && !option.Resolve(opts...).SkipCache {
		return clone(v.(*Task)), nil
	}
	out, err := p.batcher.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
	})
	if awserrors.IsUnauthorizedOperationError(err) {
		log.FromContext(ctx).Error(err, "not authorized to describe replace root volume tasks, replacing nodes instead of their root volumes")
		// A cached task's outcome can't be confirmed, so every instance is described again once the denial lapses.
		p.taskCache.Flush()
		p.taskCache.Set(describeDeniedKey, p.clk.Now(), awscache.RootVolumeDescribeDeniedTTL)
		return nil, fmt.Errorf("getting replace root volume task, %w, %w", ErrDescribeDenied, err)
	}
	if err != nil {
		return nil, fmt.Errorf("getting replace root volume task, %w", err)
	}
	p.taskCache.Delete(describeDeniedKey)
	ours := lo.FilterMap(out.ReplaceRootVolumeTasks, func(t ec2types.ReplaceRootVolumeTask, _ int) (Task, bool) {
		task := newTask(t)
		return task, task.Ours() && task.ID != ""
	})
	if len(ours) == 0 {
		return p.update(instanceID, nil, false), nil
	}
	return p.update(instanceID, lo.ToPtr(lo.MaxBy(ours, newer)), false), nil
}

func (p *DefaultProvider) SnapshotsReadable(ctx context.Context, snapshotIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	misses := p.cachedSnapshots(lo.Uniq(snapshotIDs), out)
	if len(misses) == 0 {
		return out, nil
	}
	// Only misses take the lock, so cache hits never wait on another check's describe. Checking the cache again under
	// the lock lets concurrent checks of the same snapshots make one call.
	p.snapshotMu.Lock()
	defer p.snapshotMu.Unlock()
	if misses = p.cachedSnapshots(misses, out); len(misses) == 0 {
		return out, nil
	}
	found, err := p.describeSnapshots(ctx, misses)
	if err != nil {
		return out, fmt.Errorf("describing snapshots, %w", err)
	}
	for _, id := range misses {
		out[id] = found[id]
		p.snapshotCache.SetDefault(id, found[id])
	}
	return out, nil
}

// cachedSnapshots adds the cached results among snapshotIDs to out and returns the IDs it has no result for.
func (p *DefaultProvider) cachedSnapshots(snapshotIDs []string, out map[string]bool) []string {
	var misses []string
	for _, id := range snapshotIDs {
		if v, ok := p.snapshotCache.Get(id); ok {
			out[id] = v.(bool)
			continue
		}
		misses = append(misses, id)
	}
	return misses
}

// describeSnapshots returns the snapshots among snapshotIDs the account can create a volume from. Without owner or
// restorable-by parameters, DescribeSnapshots returns every snapshot the account can create a volume from: its own,
// those shared with it and public ones. The snapshot-id filter drops the ones it can't read from the result, where
// listing them in SnapshotIds would fail the whole call.
func (p *DefaultProvider) describeSnapshots(ctx context.Context, snapshotIDs []string) (map[string]bool, error) {
	found := map[string]bool{}
	for _, chunk := range lo.Chunk(snapshotIDs, 200) {
		paginator := ec2.NewDescribeSnapshotsPaginator(p.ec2api, &ec2.DescribeSnapshotsInput{
			Filters: []ec2types.Filter{{Name: aws.String("snapshot-id"), Values: chunk}},
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			for _, snapshot := range page.Snapshots {
				found[lo.FromPtr(snapshot.SnapshotId)] = true
			}
		}
	}
	return found, nil
}

func UnauthorizedReason(action string) string {
	return strings.TrimPrefix(action, "ec2:") + "Unauthorized"
}

func UnauthorizedMessage(action string) string {
	if action == "ec2:CreateTags" {
		return "Controller isn't authorized to call ec2:CreateTags to tag the task or its new root volume on create (ec2:CreateAction CreateReplaceRootVolumeTask)"
	}
	return fmt.Sprintf("Controller isn't authorized to call %s", action)
}

// update caches the instance's latest task and returns it. A created task is the latest: EC2 creates one only while no
// task is active, or returns the operation's own, and an instance's operations run one at a time. A described task
// replaces a different cached one only when it is newer, since a describe can start before a create or EC2 may not list
// a new task yet. A cached task whose outcome is known never goes back to unfinished. Every write restarts the entry's
// expiration: awscache.DefaultTTL while the task is unfinished, so a task nobody polls is described again soon, and the
// cache's default otherwise.
func (p *DefaultProvider) update(instanceID string, task *Task, created bool) *Task {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.taskCache.Get(instanceID); ok && v.(*Task) != nil {
		switch cached := v.(*Task); {
		case keepCached(cached, task, created):
			task = cached
		case task.ID == cached.ID && !finished(*cached) && finished(*task):
			// Only a transition this entry saw is counted, so a task described again after its entry expired isn't.
			observe(*task)
		}
	}
	task = clone(task)
	p.taskCache.Set(instanceID, task, lo.Ternary(task != nil && !task.Terminal(), awscache.DefaultTTL, cache.DefaultExpiration))
	return clone(task)
}

func keepCached(cached, task *Task, created bool) bool {
	if task == nil {
		return true
	}
	if task.ID != cached.ID {
		return !created && !newer(*task, *cached)
	}
	return finished(*cached) && !finished(*task)
}

// clone copies a task, so callers can't modify the cached one.
func clone(t *Task) *Task {
	if t == nil {
		return nil
	}
	return lo.ToPtr(*t)
}

// finished reports whether the task's outcome is known: it is terminal, or failing-detached, which Karpenter acts on
// before EC2 fails it.
func finished(t Task) bool { return t.Terminal() || t.Detached() }

// newer reports whether task a on an instance started after task b. Only EC2's start times are compared. Without both,
// an unfinished task is newer than a terminal one, since EC2 runs one task on an instance at a time.
func newer(a, b Task) bool {
	if a.StartTime.IsZero() || b.StartTime.IsZero() {
		return !a.Terminal() && b.Terminal()
	}
	return a.StartTime.After(b.StartTime)
}

func observe(task Task) {
	outcome := OutcomeFailed
	switch {
	case task.Succeeded():
		outcome = OutcomeSucceeded
	case task.Detached():
		outcome = OutcomeFailedDetached
	}
	labels := map[string]string{outcomeLabel: outcome}
	TasksTotal.Inc(labels)
	if !task.StartTime.IsZero() && !task.CompleteTime.IsZero() && !task.CompleteTime.Before(task.StartTime) {
		TaskDurationSeconds.Observe(task.CompleteTime.Sub(task.StartTime).Seconds(), labels)
	}
}
