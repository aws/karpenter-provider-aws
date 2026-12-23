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

package fake

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Pallinder/go-randomdata"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
)

// ReplaceRootVolumeTaskBehavior fakes EC2 replace root volume tasks. Created tasks stay pending until
// SetReplaceRootVolumeTaskState. Like EC2, a client token is scoped to the instance: reusing it with the same image and
// tags returns the original task in its current state, finished or not, and reusing it with another image or other tags,
// in any order, fails with IdempotentParameterMismatch. A create with a new token fails with IncorrectInstanceState
// while another task on the instance is unfinished.
type ReplaceRootVolumeTaskBehavior struct {
	CreateReplaceRootVolumeTaskBehavior    MockedFunction[ec2.CreateReplaceRootVolumeTaskInput, ec2.CreateReplaceRootVolumeTaskOutput]
	DescribeReplaceRootVolumeTasksBehavior MockedFunction[ec2.DescribeReplaceRootVolumeTasksInput, ec2.DescribeReplaceRootVolumeTasksOutput]

	mu                                   sync.Mutex
	replaceRootVolumeTasks               map[string]ec2types.ReplaceRootVolumeTask
	replaceRootVolumeTaskTokens          map[replaceRootVolumeTaskToken]replaceRootVolumeTaskRequest
	replaceRootVolumeTaskDeniedAction    string
	describeReplaceRootVolumeTasksDenied bool
	unreadableSnapshotImages             map[string]bool
}

// SetReplaceRootVolumeTaskSnapshotUnreadable makes a real CreateReplaceRootVolumeTask toward the image fail with
// InvalidSnapshot.NotFound, as EC2 does when the account can't read the image's root snapshot, such as an AMI shared
// with launch permission only. Like EC2, the dry run still succeeds.
func (b *ReplaceRootVolumeTaskBehavior) SetReplaceRootVolumeTaskSnapshotUnreadable(imageID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unreadableSnapshotImages == nil {
		b.unreadableSnapshotImages = map[string]bool{}
	}
	b.unreadableSnapshotImages[imageID] = true
}

// DenyDescribeReplaceRootVolumeTasks makes DescribeReplaceRootVolumeTasks, dry run or not, fail with
// UnauthorizedOperation, as EC2 does when the role lacks ec2:DescribeReplaceRootVolumeTasks.
func (b *ReplaceRootVolumeTaskBehavior) DenyDescribeReplaceRootVolumeTasks(denied bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.describeReplaceRootVolumeTasksDenied = denied
}

// DenyReplaceRootVolumeTask makes CreateReplaceRootVolumeTask, dry run or not, fail with UnauthorizedOperation naming
// action, as EC2 does when the role lacks ec2:CreateReplaceRootVolumeTask or ec2:CreateTags for the task's or new root
// volume's tags. An empty action allows the call again.
func (b *ReplaceRootVolumeTaskBehavior) DenyReplaceRootVolumeTask(action string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replaceRootVolumeTaskDeniedAction = action
}

func (b *ReplaceRootVolumeTaskBehavior) resetReplaceRootVolumeTasks() {
	b.CreateReplaceRootVolumeTaskBehavior.Reset()
	b.DescribeReplaceRootVolumeTasksBehavior.Reset()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replaceRootVolumeTasks = nil
	b.replaceRootVolumeTaskTokens = nil
	b.replaceRootVolumeTaskDeniedAction = ""
	b.describeReplaceRootVolumeTasksDenied = false
	b.unreadableSnapshotImages = nil
}

type replaceRootVolumeTaskToken struct{ instanceID, token string }

// replaceRootVolumeTaskRequest is what EC2 compares when a client token is reused.
type replaceRootVolumeTaskRequest struct {
	taskID  string
	imageID string
	tags    []ec2types.Tag
}

func ReplaceRootVolumeTaskID() string {
	return fmt.Sprintf("replacevol-%s", strings.ToLower(randomdata.Alphanumeric(17)))
}

func fakeReplaceRootVolumeTaskTerminal(state ec2types.ReplaceRootVolumeTaskState) bool {
	return state == ec2types.ReplaceRootVolumeTaskStateSucceeded || state == ec2types.ReplaceRootVolumeTaskStateFailed ||
		state == ec2types.ReplaceRootVolumeTaskStateFailedDetached
}

// PutReplaceRootVolumeTask stores a task as is, for example one created outside Karpenter or before a restart.
func (b *ReplaceRootVolumeTaskBehavior) PutReplaceRootVolumeTask(task ec2types.ReplaceRootVolumeTask) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.replaceRootVolumeTasks == nil {
		b.replaceRootVolumeTasks = map[string]ec2types.ReplaceRootVolumeTask{}
	}
	b.replaceRootVolumeTasks[aws.ToString(task.ReplaceRootVolumeTaskId)] = task
}

func (b *ReplaceRootVolumeTaskBehavior) GetReplaceRootVolumeTask(id string) (ec2types.ReplaceRootVolumeTask, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	task, ok := b.replaceRootVolumeTasks[id]
	return task, ok
}

// SetReplaceRootVolumeTaskState moves a stored task to state, setting CompleteTime when the state is terminal.
func (b *ReplaceRootVolumeTaskBehavior) SetReplaceRootVolumeTaskState(id string, state ec2types.ReplaceRootVolumeTaskState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	task, ok := b.replaceRootVolumeTasks[id]
	if !ok {
		panic(fmt.Sprintf("replace root volume task %s does not exist", id))
	}
	task.TaskState = state
	if fakeReplaceRootVolumeTaskTerminal(state) {
		task.CompleteTime = aws.String(time.Now().UTC().Format(time.RFC3339))
	}
	b.replaceRootVolumeTasks[id] = task
}

// CreateReplaceRootVolumeTask is defined on EC2API rather than the behavior so that it shadows the embedded sdk.EC2API.
//
//nolint:gocyclo
func (e *EC2API) CreateReplaceRootVolumeTask(_ context.Context, input *ec2.CreateReplaceRootVolumeTaskInput, _ ...func(*ec2.Options)) (*ec2.CreateReplaceRootVolumeTaskOutput, error) {
	b := &e.ReplaceRootVolumeTaskBehavior
	return b.CreateReplaceRootVolumeTaskBehavior.Invoke(input, func(input *ec2.CreateReplaceRootVolumeTaskInput) (*ec2.CreateReplaceRootVolumeTaskOutput, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.replaceRootVolumeTasks == nil {
			b.replaceRootVolumeTasks = map[string]ec2types.ReplaceRootVolumeTask{}
		}
		if b.replaceRootVolumeTaskTokens == nil {
			b.replaceRootVolumeTaskTokens = map[replaceRootVolumeTaskToken]replaceRootVolumeTaskRequest{}
		}
		if action := b.replaceRootVolumeTaskDeniedAction; action != "" {
			return nil, unauthorizedOperation(action, fmt.Sprintf("arn:aws:ec2:%s:123456789012:instance/%s", DefaultRegion, aws.ToString(input.InstanceId)))
		}
		if lo.FromPtr(input.DryRun) {
			return nil, &smithy.GenericAPIError{
				Code:    "DryRunOperation",
				Message: "Request would have succeeded, but DryRun flag is set.",
			}
		}
		var tags []ec2types.Tag
		for _, spec := range input.TagSpecifications {
			if spec.ResourceType == ec2types.ResourceTypeReplaceRootVolumeTask {
				tags = append(tags, spec.Tags...)
			}
		}
		key := replaceRootVolumeTaskToken{instanceID: aws.ToString(input.InstanceId), token: aws.ToString(input.ClientToken)}
		if req, ok := b.replaceRootVolumeTaskTokens[key]; ok && key.token != "" {
			if req.imageID != aws.ToString(input.ImageId) || !slices.EqualFunc(req.tags, tags, func(a, b ec2types.Tag) bool {
				return aws.ToString(a.Key) == aws.ToString(b.Key) && aws.ToString(a.Value) == aws.ToString(b.Value)
			}) {
				return nil, &smithy.GenericAPIError{
					Code:    "IdempotentParameterMismatch",
					Message: "Not all arguments for this idempotent request match with similar requests",
				}
			}
			task := b.replaceRootVolumeTasks[req.taskID]
			return &ec2.CreateReplaceRootVolumeTaskOutput{ReplaceRootVolumeTask: &task}, nil
		}
		// EC2 answers a client token it has seen before checking the image's snapshot.
		if b.unreadableSnapshotImages[aws.ToString(input.ImageId)] {
			return nil, &smithy.GenericAPIError{Code: "InvalidSnapshot.NotFound", Message: "The snapshot does not exist."}
		}
		for _, task := range b.replaceRootVolumeTasks {
			if aws.ToString(task.InstanceId) == aws.ToString(input.InstanceId) && !fakeReplaceRootVolumeTaskTerminal(task.TaskState) {
				return nil, &smithy.GenericAPIError{
					Code:    "IncorrectInstanceState",
					Message: fmt.Sprintf("There is already a replace root volume task for instance %s", aws.ToString(input.InstanceId)),
				}
			}
		}
		task := ec2types.ReplaceRootVolumeTask{
			ReplaceRootVolumeTaskId:  aws.String(ReplaceRootVolumeTaskID()),
			InstanceId:               input.InstanceId,
			ImageId:                  input.ImageId,
			SnapshotId:               input.SnapshotId,
			DeleteReplacedRootVolume: input.DeleteReplacedRootVolume,
			TaskState:                ec2types.ReplaceRootVolumeTaskStatePending,
			StartTime:                aws.String(time.Now().UTC().Format(time.RFC3339)),
			Tags:                     tags,
		}
		b.replaceRootVolumeTasks[*task.ReplaceRootVolumeTaskId] = task
		if key.token != "" {
			b.replaceRootVolumeTaskTokens[key] = replaceRootVolumeTaskRequest{taskID: *task.ReplaceRootVolumeTaskId, imageID: aws.ToString(input.ImageId), tags: tags}
		}
		return &ec2.CreateReplaceRootVolumeTaskOutput{ReplaceRootVolumeTask: &task}, nil
	})
}

func unauthorizedOperation(action, resource string) error {
	return &smithy.GenericAPIError{
		Code: "UnauthorizedOperation",
		Message: fmt.Sprintf("You are not authorized to perform this operation. User: arn:aws:sts::123456789012:assumed-role/KarpenterControllerRole/karpenter "+
			"is not authorized to perform: %s on resource: %s because no identity-based policy allows the %s action. "+
			"Encoded authorization failure message: abc123", action, resource, action),
	}
}

// DescribeReplaceRootVolumeTasks supports task IDs and the instance-id, tag: and tag-key filters, like EC2. It returns
// every match on one page, sorted by task ID so results are stable.
func (e *EC2API) DescribeReplaceRootVolumeTasks(_ context.Context, input *ec2.DescribeReplaceRootVolumeTasksInput, _ ...func(*ec2.Options)) (*ec2.DescribeReplaceRootVolumeTasksOutput, error) {
	b := &e.ReplaceRootVolumeTaskBehavior
	return b.DescribeReplaceRootVolumeTasksBehavior.Invoke(input, func(input *ec2.DescribeReplaceRootVolumeTasksInput) (*ec2.DescribeReplaceRootVolumeTasksOutput, error) {
		b.mu.Lock()
		denied := b.describeReplaceRootVolumeTasksDenied
		b.mu.Unlock()
		if denied {
			return nil, unauthorizedOperation("ec2:DescribeReplaceRootVolumeTasks", "*")
		}
		if lo.FromPtr(input.DryRun) {
			return nil, &smithy.GenericAPIError{Code: "DryRunOperation", Message: "Request would have succeeded, but DryRun flag is set."}
		}
		for _, filter := range input.Filters {
			name := aws.ToString(filter.Name)
			if name != "instance-id" && name != "tag-key" && !strings.HasPrefix(name, "tag:") {
				return nil, &smithy.GenericAPIError{Code: "InvalidParameterValue", Message: fmt.Sprintf("unsupported filter %s", name)}
			}
			// EC2 fails the whole call when an instance ID can't be decoded, and returns nothing for one that doesn't
			// exist.
			if name == "instance-id" {
				if _, bad := lo.Find(filter.Values, func(id string) bool { return !strings.HasPrefix(id, "i-") }); bad {
					return nil, &smithy.GenericAPIError{Code: "InvalidParameterValue", Message: "Invalid Id"}
				}
			}
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		tasks := lo.Filter(lo.Values(b.replaceRootVolumeTasks), func(task ec2types.ReplaceRootVolumeTask, _ int) bool {
			if len(input.ReplaceRootVolumeTaskIds) > 0 && !slices.Contains(input.ReplaceRootVolumeTaskIds, aws.ToString(task.ReplaceRootVolumeTaskId)) {
				return false
			}
			return lo.EveryBy(input.Filters, func(filter ec2types.Filter) bool { return replaceRootVolumeTaskMatches(task, filter) })
		})
		sort.Slice(tasks, func(i, j int) bool {
			return aws.ToString(tasks[i].ReplaceRootVolumeTaskId) < aws.ToString(tasks[j].ReplaceRootVolumeTaskId)
		})
		return &ec2.DescribeReplaceRootVolumeTasksOutput{ReplaceRootVolumeTasks: tasks}, nil
	})
}

// replaceRootVolumeTaskMatches reports whether the task matches one of the filter's values. Filter names are checked by
// the caller.
func replaceRootVolumeTaskMatches(task ec2types.ReplaceRootVolumeTask, filter ec2types.Filter) bool {
	name := aws.ToString(filter.Name)
	switch name {
	case "instance-id":
		return slices.Contains(filter.Values, aws.ToString(task.InstanceId))
	case "tag-key":
		return lo.SomeBy(task.Tags, func(t ec2types.Tag) bool { return slices.Contains(filter.Values, aws.ToString(t.Key)) })
	}
	key := strings.TrimPrefix(name, "tag:")
	return lo.SomeBy(task.Tags, func(t ec2types.Tag) bool {
		return aws.ToString(t.Key) == key && slices.Contains(filter.Values, aws.ToString(t.Value))
	})
}
