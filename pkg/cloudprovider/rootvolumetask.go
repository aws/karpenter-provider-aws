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

package cloudprovider

import (
	"time"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
)

// RootVolumeTaskMatters reports whether the NodeClaim's latest Karpenter task can still change its drift. Only a drift
// reboot creates a task. After the reboot a drifted NodeClaim still needs it: a failed swap replaces the node instead
// of swapping again, and a succeeded one holds drift until status.imageID records its image. Disruption only acts on
// drifted NodeClaims, so it always sees the task.
func RootVolumeTaskMatters(nodeClaim *karpv1.NodeClaim) bool {
	rebooting := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	return rebooting != nil && (rebooting.IsTrue() || nodeClaim.StatusConditions().Get(karpv1.ConditionTypeDrifted).IsTrue())
}

// RootVolumeTaskStuckTimeout is how long Karpenter waits on an unfinished task once the NodeClaim's latest reboot
// ended. A swap finishes in minutes and EC2 fails a task that detached the root volume in about 30 minutes, so a task
// still unfinished this long after the node came back isn't expected to finish.
const RootVolumeTaskStuckTimeout = 2 * time.Hour

// RootVolumeTaskStuck reports whether the task is still unfinished RootVolumeTaskStuckTimeout after the NodeClaim's
// latest reboot ended. The clock starts when the reboot ended because EC2 may not report a task's start time. While the
// NodeClaim is rebooting, the reboot lifecycle's deadlines bound the wait instead.
func RootVolumeTaskStuck(nodeClaim *karpv1.NodeClaim, task *rootvolume.Task, now time.Time) bool {
	if task == nil || task.Terminal() {
		return false
	}
	rebooting := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	return rebooting.IsFalse() && now.Sub(rebooting.LastTransitionTime.Time) >= RootVolumeTaskStuckTimeout
}
