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

package performancev2

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/test/suites/performancev2/perf"
	"sigs.k8s.io/karpenter/test/suites/performancev2/perf/scenarios"
)

const (
	sdkRequests = "aws_sdk_go_request_total"
	kwokCalls   = "kwok_ec2_calls_total"
	throttles   = "karpenter_aws_api_request_throttles_total"
)

// EC2Actions are the EC2 actions apiusage gates one by one. Real calls are counted by aws_sdk_go_request_total and
// the ones KWOK fakes (launches, instances, launch templates, tags) by kwok_ec2_calls_total, so each is the full
// count Karpenter would send to EC2.
var EC2Actions = []string{
	"CreateFleet", "CreateLaunchTemplate", "CreateTags", "DeleteLaunchTemplate", "DescribeCapacityReservations",
	"DescribeImages", "DescribeInstanceTypeOfferings", "DescribeInstanceTypes", "DescribeInstances",
	"DescribeLaunchTemplates", "DescribeSecurityGroups", "DescribeSpotPriceHistory", "DescribeSubnets",
	"RunInstances", "TerminateInstances",
}

// EC2Calls is every EC2 call for action during the phase, real or answered by KWOK.
func EC2Calls(r *perf.Result, action string) float64 {
	return float64(r.Counter(sdkRequests, map[string]string{"service": "EC2", "action": action}) +
		r.Counter(kwokCalls, map[string]string{"action": action}))
}

// ec2CallsTotal is every EC2 call in the phase, less the interruption controller's DescribeInstanceStatus poller.
func ec2CallsTotal(r *perf.Result) float64 {
	return float64(r.Counter(sdkRequests, map[string]string{"service": "EC2"})+r.Counter(kwokCalls, nil)) -
		float64(r.Counter(sdkRequests, map[string]string{"service": "EC2", "action": "DescribeInstanceStatus"}))
}

// perUnit normalizes a phase's calls: per node added or removed when the phase changed the node count, else per
// minute, so a steady-state phase's rate doesn't depend on how long it ran.
func perUnit(r *perf.Result, calls float64) float64 {
	if nodes := math.Abs(float64(r.NodesNetChange)); nodes > 0 {
		return calls / nodes
	}
	if minutes := r.Total.Minutes(); minutes > 0 {
		return calls / minutes
	}
	return 0
}

func snake(s string) string {
	var b strings.Builder
	for i, c := range s {
		if unicode.IsUpper(c) && i > 0 {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(c))
	}
	return b.String()
}

// EC2ActionMetric is one action's calls per node changed, or per minute in steady state.
func EC2ActionMetric(action string) perf.Metric {
	return perf.Metric{Name: "ec2_" + snake(action), Kind: perf.KindResource, Unit: "calls/node or calls/min", Upper: true,
		Measures: fmt.Sprintf("%s calls during the phase, real (aws_sdk_go_request_total) plus answered by KWOK (kwok_ec2_calls_total), per node added or removed, or per minute when the phase didn't change the node count.", action),
		OnBreach: fmt.Sprintf("Karpenter calls %s far more often: a call moved onto a per-node, per-NodeClaim or per-requeue path, or a cache stopped holding. The report's counters split it by caller-visible series; compare with the last green run.", action),
		Value:    func(r *perf.Result) float64 { return perUnit(r, EC2Calls(r, action)) }}
}

var (
	EC2CallsMetric = perf.Metric{Name: "ec2_calls", Kind: perf.KindResource, Unit: "calls/node or calls/min", Upper: true,
		Measures: "Every EC2 call during the phase, real plus answered by KWOK, less the DescribeInstanceStatus poller, per node added or removed, or per minute when the phase didn't change the node count.",
		OnBreach: "Karpenter makes many more EC2 calls. The ec2_<action> metrics in the same phase show which action grew.",
		Value:    func(r *perf.Result) float64 { return perUnit(r, ec2CallsTotal(r)) }}
	AWSAPIThrottles = perf.Metric{Name: "aws_api_throttles", Kind: perf.KindResource, Unit: "attempts", Upper: true,
		Measures: "AWS API attempts throttled during the phase, including ones the SDK retried successfully (karpenter_aws_api_request_throttles_total).",
		OnBreach: "Karpenter hit an AWS request bucket. The counter's action label says which call; a per-node call path is the usual cause.",
		Value:    func(r *perf.Result) float64 { return float64(r.Counter(throttles, nil)) }}

	EC2ActionMetrics = lo.Map(EC2Actions, func(a string, _ int) perf.Metric { return EC2ActionMetric(a) })
	// APIUsageMetrics are the metrics apiusage adds to the provider.
	APIUsageMetrics = append([]perf.Metric{EC2CallsMetric, AWSAPIThrottles}, EC2ActionMetrics...)
)

// Scenarios are core's scenarios plus the AWS-only ones.
var Scenarios = append(append([]perf.Scenario(nil), scenarios.All...), APIUsage)

// APIUsage counts every EC2 call per action through a scale-out, a steady state and a consolidation, to catch
// order-of-magnitude regressions such as a call that moved onto a per-node path.
var APIUsage = perf.Scenario{
	Name:    "apiusage",
	Summary: "N pods of one shape (900m/3100Mi) on one NodePool: scale-out, a steady state with nothing changing, then scale-in to zero, counting every EC2 call by action.",
	Vectors: map[perf.Vector]int{perf.VectorPods: 500},
	Phases: []perf.PhaseSpec{
		{Name: "scaleOut", Summary: "N pending pods until healthy, with disruption off: EC2 calls per node launched."},
		{Name: "steady", Summary: "Nothing changes for PERF_APIUSAGE_STEADY (default 10m): EC2 calls per minute from refreshes, GC and per-node controllers."},
		{Name: "scaleIn", Summary: "Scale to zero with disruption on until the empty nodes are gone: EC2 calls per node removed."},
	},
	Run: runAPIUsage,
}

func steadyDuration() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("PERF_APIUSAGE_STEADY")); err == nil {
		return d
	}
	return 10 * time.Minute
}

func runAPIUsage(r *perf.Run) {
	GinkgoHelper()
	n := r.Size(perf.VectorPods)
	// Consolidation would change nodes during scale-out and steady state; it's turned on for scale-in.
	r.NodePool.Spec.Disruption.Budgets = []karpv1.Budget{{Nodes: "0"}}
	app := r.Deployment("app", n, "900m", "3100Mi")
	r.Create(r.NodeClass, r.NodePool)
	r.AwaitNodePoolsReady(5 * time.Minute)

	scaleOut := r.StartPhase("scaleOut")
	r.Create(app)
	report("scaleOut", scaleOut.AwaitScaleOut(n, 15*time.Minute))

	steady := r.StartPhase("steady")
	time.Sleep(steadyDuration())
	report("steady", steady.AwaitScaleOut(n, 5*time.Minute))

	ctx := context.Background()
	np := &karpv1.NodePool{}
	Expect(r.Provider.Client.Get(ctx, client.ObjectKeyFromObject(r.NodePool), np)).To(Succeed())
	stored := np.DeepCopy()
	np.Spec.Disruption.Budgets = []karpv1.Budget{{Nodes: "100%"}}
	Expect(r.Provider.Client.Patch(ctx, np, client.MergeFrom(stored))).To(Succeed())
	scaleIn := r.StartPhase("scaleIn")
	r.Scale(0, app)
	report("scaleIn", scaleIn.AwaitConsolidation(n, 0, 20*time.Minute))
}

// apiUsageGates builds a phase's Experimental gates from bounds keyed by EC2 action, or "ec2_calls" for the total,
// plus a gate on throttled attempts, which should stay near zero.
func apiUsageGates(bounds map[string]float64) []perf.Gate {
	gates := []perf.Gate{AWSAPIThrottles.Experimental(5)}
	for _, key := range lo.Keys(bounds) {
		m := EC2CallsMetric
		if key != EC2CallsMetric.Name {
			m = EC2ActionMetric(key)
		}
		gates = append(gates, m.Experimental(bounds[key]))
	}
	sort.Slice(gates, func(i, j int) bool { return gates[i].Metric.Name < gates[j].Metric.Name })
	return gates
}

// report logs a phase's EC2 calls by action, for the baseline tables.
func report(phase string, rep *perf.Result) {
	if rep == nil {
		return
	}
	parts := lo.FilterMap(EC2Actions, func(a string, _ int) (string, bool) {
		n := EC2Calls(rep, a)
		return fmt.Sprintf("%s=%v", a, n), n > 0
	})
	By(fmt.Sprintf("apiusage %s: %v nodes changed, %s, %v EC2 calls, %v throttled attempts: %s",
		phase, rep.NodesNetChange, rep.Total.Round(time.Second), ec2CallsTotal(rep), AWSAPIThrottles.Value(rep), strings.Join(parts, " ")))
}
