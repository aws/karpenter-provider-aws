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

package nodeclass

import (
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/samber/lo"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/metrics"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype"
	"github.com/aws/karpenter-provider-aws/pkg/providers/launchtemplate"
)

const (
	nodeClassSubsystem = "ec2nodeclasses"

	nodeClassLabel             = "nodeclass"
	capacityReservationIDLabel = "capacity_reservation_id"
	instanceTypeLabel          = "instance_type"
	zoneLabel                  = metrics.ZoneLabel
)

var capacityReservationID = opmetrics.Label{
	Name: capacityReservationIDLabel,
	Help: "The ID of the EC2 capacity reservation, e.g. `cr-0123456789abcdef0`.",
}

var (
	// CapacityReservationAvailableInstances and CapacityReservationTotalInstances are fed from the
	// capacity reservation reconciler's existing per-minute DescribeCapacityReservations poll, so
	// publishing them costs no additional EC2 calls. The counts are deliberately not part of the
	// EC2NodeClass status: they change as instances launch and terminate, and writing them to
	// status every minute would churn the object for data that is only consumed as a metric.
	CapacityReservationAvailableInstances = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: nodeClassSubsystem,
			Name:      "capacity_reservation_available_instances",
			Help:      "Number of instances available in the capacity reservation selected by the EC2NodeClass",
		},
		[]opmetrics.Label{
			launchtemplate.NodeClass,
			capacityReservationID,
			instancetype.InstanceType,
			metrics.Zone,
		},
		opmetrics.Alpha,
	)
	CapacityReservationTotalInstances = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: nodeClassSubsystem,
			Name:      "capacity_reservation_total_instances",
			Help:      "Total number of instances in the capacity reservation selected by the EC2NodeClass",
		},
		[]opmetrics.Label{
			launchtemplate.NodeClass,
			capacityReservationID,
			instancetype.InstanceType,
			metrics.Zone,
		},
		opmetrics.Alpha,
	)
)

// recordCapacityReservationMetrics publishes the available/total instance counts for a single
// reservation selected by the EC2NodeClass. reservation is the parsed status form (used for the
// label values so they always match status) and r is the raw EC2 form carrying the counts.
func recordCapacityReservationMetrics(nodeClassName string, reservation v1.CapacityReservation, r *ec2types.CapacityReservation) {
	labels := map[string]string{
		nodeClassLabel:             nodeClassName,
		capacityReservationIDLabel: reservation.ID,
		instanceTypeLabel:          reservation.InstanceType,
		zoneLabel:                  reservation.AvailabilityZone,
	}
	CapacityReservationAvailableInstances.Set(float64(lo.FromPtr(r.AvailableInstanceCount)), labels)
	CapacityReservationTotalInstances.Set(float64(lo.FromPtr(r.TotalInstanceCount)), labels)
}

// deleteCapacityReservationMetrics removes every capacity reservation series for the EC2NodeClass.
// It runs before re-publishing on each successful reconcile (so deselected or expired reservations
// don't leave stale series behind) and when the EC2NodeClass is deleted.
func deleteCapacityReservationMetrics(nodeClassName string) {
	labels := map[string]string{nodeClassLabel: nodeClassName}
	CapacityReservationAvailableInstances.DeletePartialMatch(labels)
	CapacityReservationTotalInstances.DeletePartialMatch(labels)
}
