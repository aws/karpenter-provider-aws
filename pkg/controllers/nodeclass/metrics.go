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
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/metrics"

	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype"
	"github.com/aws/karpenter-provider-aws/pkg/providers/launchtemplate"
)

const (
	nodeClassSubsystem         = "ec2nodeclasses"
	nodeClassLabel             = "nodeclass"
	capacityReservationIDLabel = "capacity_reservation_id"
	instanceTypeLabel          = "instance_type"
	zoneLabel                  = metrics.ZoneLabel
)

var CapacityReservationID = opmetrics.Label{
	Name: capacityReservationIDLabel,
	Help: "The ID of the capacity reservation.",
}

var (
	CapacityReservationAvailableInstances = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: nodeClassSubsystem,
			Name:      "capacity_reservation_available_instances",
			Help:      "Number of instances that can still be launched into a capacity reservation selected by the EC2NodeClass, as reported by EC2. Covers all usage of the reservation, not only instances launched by Karpenter.",
		},
		[]opmetrics.Label{
			launchtemplate.NodeClass,
			CapacityReservationID,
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
			Help:      "Total number of instances a capacity reservation selected by the EC2NodeClass reserves capacity for, as reported by EC2.",
		},
		[]opmetrics.Label{
			launchtemplate.NodeClass,
			CapacityReservationID,
			instancetype.InstanceType,
			metrics.Zone,
		},
		opmetrics.Alpha,
	)
)
