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

package ec2

import (
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/samber/lo"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// CallsTotal counts the EC2 calls KWOK answers itself. They never reach AWS, so aws_sdk_go_request_total doesn't
// see them; the two together are every EC2 call Karpenter makes.
var CallsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "kwok",
	Subsystem: "ec2",
	Name:      "calls_total",
	Help:      "EC2 calls answered by the KWOK fake instead of AWS, by action and whether the call was a dry run.",
}, []string{"action", "dry_run"})

func init() {
	crmetrics.Registry.MustRegister(CallsTotal)
}

func (c *Client) count(action string, dryRun *bool) {
	CallsTotal.WithLabelValues(action, strconv.FormatBool(lo.FromPtr(dryRun))).Inc()
}
