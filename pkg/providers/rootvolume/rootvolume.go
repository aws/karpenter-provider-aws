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
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	"github.com/aws/karpenter-provider-aws/pkg/batcher"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

// syncInterval is how long an unfinished task is read from the cache before it is described again.
const syncInterval = 15 * time.Second

// retryableErrorCodes are CreateReplaceRootVolumeTask errors that don't reject the task, so the call is retried.
var retryableErrorCodes = sets.New(
	awserrors.RateLimitingErrorCode,
	"InternalError",
	"Unavailable",
	"ServiceUnavailable",
)

type Task struct {
	ID         string
	InstanceID string
	ImageID    string
	State      ec2types.ReplaceRootVolumeTaskState
	StartTime  time.Time
}

func (t *Task) Finished() bool {
	return t.Succeeded() || t.Failed()
}

func (t *Task) Succeeded() bool {
	return t.State == ec2types.ReplaceRootVolumeTaskStateSucceeded
}

func (t *Task) Failed() bool {
	return t.State == ec2types.ReplaceRootVolumeTaskStateFailed || t.State == ec2types.ReplaceRootVolumeTaskStateFailedDetached
}

type Provider interface {
	// Replace starts a task, tagged with tags, that replaces the instance's root volume with one restored from the
	// AMI, or returns the instance's unfinished task so the caller waits for it instead.
	Replace(ctx context.Context, instanceID, imageID, operationID string, tags map[string]string) (*Task, error)
	// LatestTask returns the instance's most recent task, or nil when it has none. A finished task can't change, so it
	// is read from the cache, and an unfinished one is described again once it is older than syncInterval.
	LatestTask(ctx context.Context, instanceID string) (*Task, error)
}

type DefaultProvider struct {
	ec2api  sdk.EC2API
	batcher *batcher.DescribeReplaceRootVolumeTasksBatcher
	clk     clock.Clock
	// tasks holds a cachedTask per instance ID.
	tasks *cache.Cache
	mu    sync.Mutex
}

type cachedTask struct {
	// task is the instance's latest task, or nil when it has none.
	task        *Task
	describedAt time.Time
}

func NewDefaultProvider(ctx context.Context, ec2api sdk.EC2API, clk clock.Clock, tasks *cache.Cache) *DefaultProvider {
	return &DefaultProvider{
		ec2api:  ec2api,
		batcher: batcher.NewDescribeReplaceRootVolumeTasksBatcher(ctx, ec2api),
		clk:     clk,
		tasks:   tasks,
	}
}

func (p *DefaultProvider) Replace(ctx context.Context, instanceID, imageID, operationID string, tags map[string]string) (*Task, error) {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("image-id", imageID))
	// The ClientToken alone can't find a running task: EC2 doesn't always reject a reused token whose AMI changed.
	task, err := p.describe(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	if task != nil && !task.Finished() {
		log.FromContext(ctx).WithValues("task-id", task.ID).V(1).Info("waiting for running root volume replacement task")
		return task, nil
	}
	out, err := p.ec2api.CreateReplaceRootVolumeTask(ctx, &ec2.CreateReplaceRootVolumeTaskInput{
		InstanceId:               aws.String(instanceID),
		ImageId:                  aws.String(imageID),
		DeleteReplacedRootVolume: aws.Bool(true),
		ClientToken:              aws.String(clientToken(operationID)),
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeReplaceRootVolumeTask,
			Tags:         utils.EC2MergeTags(tags),
		}},
	})
	if err != nil {
		if awserrors.IsNotFound(err) {
			return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("creating root volume replacement task, %w", err))
		}
		if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok && apiErr.ErrorFault() != smithy.FaultServer && !retryableErrorCodes.Has(apiErr.ErrorCode()) {
			return nil, cloudprovider.NewNodeRebootFailedError(fmt.Errorf("creating root volume replacement task, %w", err))
		}
		return nil, fmt.Errorf("creating root volume replacement task, %w", err)
	}
	task = newTask(out.ReplaceRootVolumeTask)
	p.tasks.SetDefault(instanceID, &cachedTask{task: task, describedAt: p.clk.Now()})
	log.FromContext(ctx).WithValues("task-id", task.ID).Info("created root volume replacement task")
	return task, nil
}

func (p *DefaultProvider) LatestTask(ctx context.Context, instanceID string) (*Task, error) {
	if entry, ok := p.tasks.Get(instanceID); ok {
		if cached := entry.(*cachedTask); cached.task == nil || cached.task.Finished() || p.clk.Since(cached.describedAt) < syncInterval {
			return cached.task, nil
		}
	}
	return p.describe(ctx, instanceID)
}

// describe caches and returns the latest task of the instance that carries this cluster's tag, so a task created
// outside Karpenter never decides a drift answer. Concurrent lookups of different instances share one call.
func (p *DefaultProvider) describe(ctx context.Context, instanceID string) (*Task, error) {
	out, err := p.batcher.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
	})
	if err != nil {
		// Repair reboots also add a Rebooting condition, and their accounts may not grant this permission. An
		// EC2NodeClass only replaces root volumes when the controller is authorized to describe tasks, so a denied
		// lookup means there is no task Karpenter created.
		if !awserrors.IsUnauthorizedOperationError(err) {
			return nil, fmt.Errorf("describing root volume replacement tasks, %w", err)
		}
		log.FromContext(ctx).V(1).Info("not authorized to describe root volume replacement tasks, treating the instance as having none")
		out = &ec2.DescribeReplaceRootVolumeTasksOutput{}
	}
	clusterTag := fmt.Sprintf("kubernetes.io/cluster/%s", options.FromContext(ctx).ClusterName)
	var latest *Task
	for i := range out.ReplaceRootVolumeTasks {
		if _, ok := lo.Find(out.ReplaceRootVolumeTasks[i].Tags, func(tag ec2types.Tag) bool {
			return lo.FromPtr(tag.Key) == clusterTag && lo.FromPtr(tag.Value) == "owned"
		}); !ok {
			continue
		}
		if task := newTask(&out.ReplaceRootVolumeTasks[i]); latest == nil || task.StartTime.After(latest.StartTime) {
			latest = task
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recordFinished(instanceID, latest)
	p.tasks.SetDefault(instanceID, &cachedTask{task: latest, describedAt: p.clk.Now()})
	return latest, nil
}

// recordFinished counts a task once, when it is first seen finished after being seen unfinished.
func (p *DefaultProvider) recordFinished(instanceID string, latest *Task) {
	if latest == nil || !latest.Finished() {
		return
	}
	entry, ok := p.tasks.Get(instanceID)
	if !ok {
		return
	}
	if previous := entry.(*cachedTask).task; previous != nil && previous.ID == latest.ID && !previous.Finished() {
		TasksTotal.Inc(map[string]string{stateLabel: string(latest.State)})
	}
}

func newTask(task *ec2types.ReplaceRootVolumeTask) *Task {
	startTime, _ := time.Parse(time.RFC3339, lo.FromPtr(task.StartTime))
	return &Task{
		ID:         lo.FromPtr(task.ReplaceRootVolumeTaskId),
		InstanceID: lo.FromPtr(task.InstanceId),
		ImageID:    lo.FromPtr(task.ImageId),
		State:      task.TaskState,
		StartTime:  startTime,
	}
}

// clientToken fits the operation ID into the 64 characters EC2 allows, staying the same on every retry.
func clientToken(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return hex.EncodeToString(sum[:])
}
