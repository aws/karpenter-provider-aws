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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

// TokenTagKey tags every replace root volume task Karpenter creates with the SHA-256 of its operationID. EC2 does
// not return a task's client token, so the tag is how Karpenter recognizes its own tasks.
const TokenTagKey = "karpenter.k8s.aws/replace-root-volume-token" //nolint:gosec // a tag key, not a credential

// TaskStateFailingDetached is a task that is failing after EC2 detached the original root volume, a state the SDK
// enum doesn't declare (https://github.com/aws/aws-sdk-go-v2/issues/3691). EC2 takes about 30 minutes to mark it
// failed, and the instance is unreachable from this state until it does.
const TaskStateFailingDetached = ec2types.ReplaceRootVolumeTaskState("failing-detached")

// TaskMatters reports whether the NodeClaim's latest Karpenter task can still change its drift. Only a drift reboot
// creates a task. After the reboot a drifted NodeClaim still needs it: a failed swap replaces the node instead of
// swapping again, and a succeeded one counts as the node's image until status.imageID catches up. Disruption only acts
// on drifted NodeClaims, so it always sees the task.
func TaskMatters(nodeClaim *karpv1.NodeClaim) bool {
	rebooting := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	return rebooting != nil && (rebooting.IsTrue() || nodeClaim.StatusConditions().Get(karpv1.ConditionTypeDrifted).IsTrue())
}

// StuckTimeout is how long Karpenter waits on an unfinished task once the reboot that created it ended. A swap finishes
// in minutes and EC2 fails a task that detached the root volume in about 30 minutes, so a task still unfinished this
// long after the node came back isn't expected to finish.
const StuckTimeout = 2 * time.Hour

// Stuck reports whether the task is still unfinished StuckTimeout after the NodeClaim's reboot ended. The clock starts
// when the reboot ended because EC2 may not report a task's start time. While the NodeClaim is rebooting, the reboot
// lifecycle's deadlines bound the wait instead.
func Stuck(nodeClaim *karpv1.NodeClaim, task *Task, now time.Time) bool {
	if task == nil || task.Terminal() {
		return false
	}
	rebooting := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	return rebooting.IsFalse() && now.Sub(rebooting.LastTransitionTime.Time) >= StuckTimeout
}

type Task struct {
	ID         string
	InstanceID string
	// ImageID is the AMI the task replaces the root volume from. It is empty for launch-state and snapshot tasks.
	ImageID      string
	State        ec2types.ReplaceRootVolumeTaskState
	StartTime    time.Time
	CompleteTime time.Time
	// Token is the value of TokenTagKey, or empty for tasks Karpenter did not create.
	Token string
}

func newTask(t ec2types.ReplaceRootVolumeTask) Task {
	return Task{
		ID:           aws.ToString(t.ReplaceRootVolumeTaskId),
		InstanceID:   aws.ToString(t.InstanceId),
		ImageID:      aws.ToString(t.ImageId),
		State:        t.TaskState,
		StartTime:    parseTime(t.StartTime),
		CompleteTime: parseTime(t.CompleteTime),
		Token: lo.FromPtr(lo.FindOrElse(t.Tags, ec2types.Tag{}, func(tag ec2types.Tag) bool {
			return aws.ToString(tag.Key) == TokenTagKey
		}).Value),
	}
}

// parseTime returns the zero time for an empty or unrecognized value.
func parseTime(s *string) time.Time {
	t, _ := time.Parse(time.RFC3339, aws.ToString(s))
	return t
}

func (t *Task) Ours() bool { return t != nil && t.Token != "" }

func (t *Task) Of(operationID string) bool { return t != nil && t.Token == Token(operationID) }

// Terminal is false for unknown states.
func (t *Task) Terminal() bool {
	switch t.State {
	case ec2types.ReplaceRootVolumeTaskStateSucceeded, ec2types.ReplaceRootVolumeTaskStateFailed,
		ec2types.ReplaceRootVolumeTaskStateFailedDetached:
		return true
	default:
		return false
	}
}

func (t *Task) Succeeded() bool { return t.State == ec2types.ReplaceRootVolumeTaskStateSucceeded }

func (t *Task) Failed() bool { return t.Terminal() && !t.Succeeded() }

// ImageUnrecorded reports whether the task succeeded with an image that status.imageID doesn't show yet.
func (t *Task) ImageUnrecorded(statusImageID string) bool {
	return t != nil && t.Succeeded() && t.ImageID != "" && t.ImageID != statusImageID
}

// Detached returns whether the task left the instance without a usable root volume: it is failing-detached, or ended
// failed-detached. A failing-detached task isn't terminal yet, but every one observed ended failed with the instance
// unreachable meanwhile, so its outcome is treated as known.
func (t *Task) Detached() bool {
	return t != nil && (t.State == TaskStateFailingDetached || t.State == ec2types.ReplaceRootVolumeTaskStateFailedDetached)
}

// Provider makes every CreateReplaceRootVolumeTask and DescribeReplaceRootVolumeTasks call. Unless both the
// ReplaceRootVolume AWS feature gate and the InPlaceDrift feature gate are enabled it makes none: Get returns no task
// and Replace returns a NodeRebootFailedError.
type Provider interface {
	// Replace uses the operation's Token as EC2's client token, so a retry returns the operation's task in its current
	// state, failed or not, instead of starting another. An EC2 rejection a retry can't fix returns a
	// NodeRebootFailedError naming EC2's error code, or for a denial only the denied action, and a terminated instance a
	// NodeClaimNotFoundError. Other errors are retryable and make the next Get describe the instance.
	Replace(ctx context.Context, instanceID, imageID, operationID string, tags map[string]string) (*Task, error)
	// Get returns the most recent task Karpenter created on the instance, or nil. It answers from the cache, which Get
	// and Replace fill, unless SkipCache is passed. While describe is denied it returns ErrDescribeDenied for
	// awscache.RootVolumeDescribeDeniedTTL, even for a cached task.
	Get(ctx context.Context, instanceID string, opts ...Options) (*Task, error)
}
