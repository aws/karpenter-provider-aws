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

package subnet

import (
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"sigs.k8s.io/karpenter/pkg/metrics"
)

const (
	subnetSubsystem = "subnets"
	subnetIDLabel   = "subnet_id"
	zoneLabel       = "zone"
	zoneIDLabel     = "zone_id"
)

var subnetLabels = []opmetrics.Label{
	{Name: subnetIDLabel, Help: "The ID of the subnet, e.g. `subnet-0123456789abcdef0`."},
	{Name: zoneLabel, Help: "The availability zone of the subnet, e.g. `us-west-2a`."},
	{Name: zoneIDLabel, Help: "The availability zone ID of the subnet, e.g. `usw2-az1`."},
}

var (
	AvailableIPAddresses = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subnetSubsystem,
			Name:      "available_ip_addresses",
			Help:      "Available IPv4 addresses in a subnet selected by an EC2NodeClass, as last read from EC2 minus addresses Karpenter expects in-flight launches to consume.",
		},
		subnetLabels,
		opmetrics.Alpha,
	)
	UsableIPAddresses = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subnetSubsystem,
			Name:      "usable_ip_addresses",
			Help:      "Usable IPv4 addresses in a subnet selected by an EC2NodeClass, derived from its CIDR minus the 5 addresses AWS reserves.",
		},
		subnetLabels,
		opmetrics.Alpha,
	)
)
