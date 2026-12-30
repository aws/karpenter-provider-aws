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
	"fmt"

	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

const (
	EventReasonCompleted = "CapacityReservationMigrationCompleted"
	EventReasonFailed    = "CapacityReservationMigrationFailed"
)

func completedEvent(nc *karpv1.NodeClaim, id string) events.Event {
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeNormal,
		Reason:         EventReasonCompleted,
		Message:        fmt.Sprintf("Instance is covered by capacity reservation %s, relabeled reserved", id),
		DedupeValues:   []string{string(nc.UID), id},
	}
}

func unauthorizedEvent(nodeClass *v1.EC2NodeClass) events.Event {
	return events.Event{
		InvolvedObject: nodeClass,
		Type:           corev1.EventTypeWarning,
		Reason:         EventReasonFailed,
		Message:        "Missing permission ec2:ModifyInstanceCapacityReservationAttributes, can't move nodes into capacity reservations",
		DedupeValues:   []string{string(nodeClass.UID)},
		DedupeTimeout:  grace,
	}
}

func failedEvent(nc *karpv1.NodeClaim, id string, err error) events.Event {
	code := "Unknown"
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		code = apiErr.ErrorCode()
	}
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeWarning,
		Reason:         EventReasonFailed,
		Message:        fmt.Sprintf("Failed to re-target instance at capacity reservation %s, %s", id, code),
		DedupeValues:   []string{string(nc.UID)},
		DedupeTimeout:  grace,
	}
}
