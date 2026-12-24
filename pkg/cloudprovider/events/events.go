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

package events

import (
	"fmt"
	"time"

	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
)

func NodePoolFailedToResolveNodeClass(nodePool *karpv1.NodePool) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeWarning,
		Message:        "Failed resolving NodeClass",
		DedupeValues:   []string{string(nodePool.UID)},
	}
}

func NodePoolInstanceTypeCELResolutionFailed(nodePool *karpv1.NodePool, message string) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeWarning,
		Reason:         "InstanceTypeCELResolutionFailed",
		Message:        message,
		DedupeValues:   []string{string(nodePool.UID)},
	}
}

func NodePoolLikelyIncorrectRequirement(nodePool *karpv1.NodePool, key, hint string) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeWarning,
		Reason:         "LikelyIncorrectRequirement",
		Message:        fmt.Sprintf("Karpenter doesn't use requirement %q to choose instances, it only sets it as a node label. %s", key, hint),
		DedupeValues:   []string{string(nodePool.UID), key},
	}
}

func NodeClaimFailedToResolveNodeClass(nodeClaim *karpv1.NodeClaim) events.Event {
	return events.Event{
		InvolvedObject: nodeClaim,
		Type:           corev1.EventTypeWarning,
		Message:        "Failed resolving NodeClass",
		DedupeValues:   []string{string(nodeClaim.UID)},
	}
}

// NodePoolZonalShiftDetected is emitted when a zone the NodePool can provision into becomes shifted away from.
func NodePoolZonalShiftDetected(nodePool *karpv1.NodePool, zoneName, zoneID string) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeWarning,
		Reason:         "ZonalShiftActive",
		Message:        fmt.Sprintf("Zonal shift detected: offerings in zone %s (%s) are unavailable for this NodePool", zoneName, zoneID),
		DedupeValues:   []string{string(nodePool.UID), zoneID},
	}
}

// NodePoolZonalShiftCleared is emitted when a previously shifted zone the NodePool can provision into is restored.
func NodePoolZonalShiftCleared(nodePool *karpv1.NodePool, zoneName, zoneID string) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeNormal,
		Reason:         "ZonalShiftCleared",
		Message:        fmt.Sprintf("Zonal shift cleared: offerings in zone %s (%s) are restored for this NodePool", zoneName, zoneID),
		DedupeValues:   []string{string(nodePool.UID), zoneID},
	}
}

func NodeClaimInPlaceUpgradeFallback(nodeClaim *karpv1.NodeClaim, amiID, cause string) events.Event {
	return events.Event{
		InvolvedObject: nodeClaim,
		Type:           corev1.EventTypeNormal,
		Reason:         "InPlaceUpgradeFallback",
		Message:        fmt.Sprintf("Node will be replaced instead of replacing its root volume with %s: %s", lo.Ternary(amiID != "", amiID, "no target AMI"), cause),
		DedupeValues:   []string{string(nodeClaim.UID), amiID, cause},
		DedupeTimeout:  time.Hour,
	}
}

func NodeClaimRootVolumeReplacementDetached(nodeClaim *karpv1.NodeClaim, taskID string) events.Event {
	return events.Event{
		InvolvedObject: nodeClaim,
		Type:           corev1.EventTypeWarning,
		Reason:         "RootVolumeReplacementDetached",
		Message:        fmt.Sprintf("Replace root volume task %s left the instance without a root volume, replacing the node", taskID),
		DedupeValues:   []string{string(nodeClaim.UID), taskID},
	}
}

func NodeClaimRootVolumeReplacementStuck(nodeClaim *karpv1.NodeClaim, taskID string, state string) events.Event {
	return events.Event{
		InvolvedObject: nodeClaim,
		Type:           corev1.EventTypeWarning,
		Reason:         "RootVolumeReplacementStuck",
		Message:        fmt.Sprintf("Replace root volume task %s is still %s long after the reboot ended, treating it as failed; if the node is replaced, its original root volume may be left behind", taskID, state),
		DedupeValues:   []string{string(nodeClaim.UID), taskID},
	}
}
