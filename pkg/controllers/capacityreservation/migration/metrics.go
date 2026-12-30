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
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/metrics"
)

const (
	subsystem = "capacity_reservation_migration"

	resultSuccess      = "success"
	resultUnauthorized = "unauthorized"
	resultThrottled    = "throttled"
	resultError        = "error"

	caseOnDemand = "on_demand"
	caseOrphaned = "orphaned"

	reasonPreferenceOpen        = "preference_open"
	reasonNoCompatibleCR        = "no_compatible_cr"
	reasonNodePoolIncompatible  = "nodepool_incompatible"
	reasonNoCapacity            = "no_capacity"
	reasonPodIncompatible       = "pod_incompatible"
	reasonDaemonSetIncompatible = "daemonset_incompatible"
	reasonWaitingForTarget      = "waiting_for_target"
)

var ineligibleReasons = []string{reasonPreferenceOpen, reasonNoCompatibleCR, reasonNodePoolIncompatible, reasonNoCapacity, reasonPodIncompatible, reasonDaemonSetIncompatible, reasonWaitingForTarget}

var (
	resultLabel = opmetrics.Label{
		Name: "result",
		Help: "The outcome of the ModifyInstanceCapacityReservationAttributes call.",
		Values: []opmetrics.Value{
			{Name: resultSuccess, Help: "EC2 accepted the new target."},
			{Name: resultUnauthorized, Help: "The controller role lacks ec2:ModifyInstanceCapacityReservationAttributes."},
			{Name: resultThrottled, Help: "EC2 throttled the request."},
			{Name: resultError, Help: "Any other error. EC2 may still have applied a call that failed with a server error; the next DescribeInstances decides."},
		},
	}
	caseLabel = opmetrics.Label{
		Name: "case",
		Help: "Why the node was moved.",
		Values: []opmetrics.Value{
			{Name: caseOnDemand, Help: "An on-demand node, timed from the first pass that found a free compatible slot it could move into."},
			{Name: caseOrphaned, Help: "A node whose targeted capacity reservation expired or was canceled, timed from the first pass that saw EC2 no longer covers it."},
		},
	}
	reasonLabel = opmetrics.Label{
		Name: metrics.ReasonLabel,
		Help: "Why a node is not moved.",
		Values: []opmetrics.Value{
			{Name: reasonPreferenceOpen, Help: "The instance has capacity reservation preference open, which EC2 can't re-target."},
			{Name: reasonNoCompatibleCR, Help: "No capacity reservation selected by the EC2NodeClass matches the instance."},
			{Name: reasonNodePoolIncompatible, Help: "The NodePool requirements don't allow the reserved labels."},
			{Name: reasonNoCapacity, Help: "Every compatible capacity reservation is full."},
			{Name: reasonPodIncompatible, Help: "A pod on the node requires labels the reserved node wouldn't have."},
			{Name: reasonDaemonSetIncompatible, Help: "A DaemonSet that tolerates the node's taints would start running on it once it's labeled reserved."},
			{Name: reasonWaitingForTarget, Help: "EC2 queued the node for its target capacity reservation, which is full. EC2 covers it when a slot frees, and rejects moving it elsewhere."},
		},
	}

	MigrationAttemptsTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "attempts_total",
			Help:      "Number of ModifyInstanceCapacityReservationAttributes calls made to move a running node into a capacity reservation.",
		},
		[]opmetrics.Label{resultLabel},
		opmetrics.Alpha,
	)
	MigrationCoverageDurationSeconds = opmetrics.NewPrometheusHistogram(
		crmetrics.Registry,
		prometheus.HistogramOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "coverage_duration_seconds",
			Help:      "Seconds from the first pass that saw a node could move into a capacity reservation to the pass that relabeled it reserved. The time restarts when the move stops being possible: no free compatible slot, the node became ineligible, or EC2 denied the call. Passes run about once a minute, so a value can be off by up to a minute.",
			Buckets:   []float64{30, 60, 120, 300, 600, 1800, 3600, 7200},
		},
		[]opmetrics.Label{caseLabel},
		opmetrics.Alpha,
	)
	MigrationIneligible = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "ineligible",
			Help:      "Number of on-demand or orphaned nodes not moved in the last pass, by reason.",
		},
		[]opmetrics.Label{reasonLabel},
		opmetrics.Alpha,
	)
)
