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

package scheduling_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/test/scheduling"
)

func TestScheduling(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Scheduling label coverage")
}

var _ = Describe("Well-known label coverage", func() {
	It("should cover all well-known and normalized labels", func() {
		covered := sets.New[string]()
		for _, selector := range scheduling.Selectors("test-nodepool", "us-west-2") {
			for key := range selector {
				covered.Insert(key)
			}
		}
		for _, requirements := range scheduling.Requirements("usw2-az1") {
			for _, requirement := range requirements {
				covered.Insert(requirement.Key)
			}
		}
		// These labels are exercised by dedicated scheduling specs that create cloud
		// resources, rather than the shared selector table.
		exemptions := map[string]struct {
			spec   string
			marker string
			reason string
		}{
			v1.LabelCapacityReservationID: {
				"should schedule against a specific reservation ID",
				"LabelCapacityReservationID",
				"the reservation-ID spec creates an ODCR and selects its discovered ID",
			},
			v1.LabelCapacityReservationType: {
				"should schedule against a specific reservation type",
				"LabelCapacityReservationType",
				"the reservation-type spec creates an ODCR and constrains the reserved instance type",
			},
			v1.LabelCapacityReservationInterruptible: {
				"should schedule against a specific reservation interruptibiltiy",
				"LabelCapacityReservationInterruptible",
				"the interruptibility table creates both ODCR and IODCR capacity",
			},
			v1.LabelPlacementGroupID: {
				"should launch an instance into a partition placement group targeting a specific partition",
				"LabelPlacementGroupID",
				"the placement-group spec creates a group and verifies its discovered ID on the node",
			},
			v1.LabelPlacementGroupPartition: {
				"should launch an instance into a partition placement group targeting a specific partition",
				"LabelPlacementGroupPartition",
				"the placement-group spec creates a partition group and selects partition 5",
			},
		}
		markers := dedicatedCoverageMarkers(schedulingSpecSource())
		required := karpv1.WellKnownLabels.Clone()
		for key := range karpv1.NormalizedLabels {
			required.Insert(key)
		}
		for key, exemption := range exemptions {
			Expect(exemption.reason).ToNot(BeEmpty(), "exemption for %q must explain its dedicated coverage", key)
			Expect(required.Has(key)).To(BeTrue(), "exemption for %q is stale", key)
			Expect(covered.Has(key)).To(BeFalse(), "exemption for %q is already covered by the shared table", key)
			Expect(markers[exemption.spec].Has(exemption.marker)).To(BeTrue(),
				"exemption for %q requires a coverage marker in %q", key, exemption.spec)
			covered.Insert(key)
		}
		Expect(sets.List(required.Difference(covered))).To(BeEmpty(),
			"labels have no scheduling coverage; add them to the shared selector table and exercise them in an e2e spec, or document a dedicated-spec exemption")
	})

	It("should use every shared selector case in the scheduling specs", func() {
		source := schedulingSpecSource()
		used := map[string]sets.Set[string]{"Selectors": sets.New[string](), "Requirements": sets.New[string]()}
		ast.Inspect(source, func(node ast.Node) bool {
			index, ok := node.(*ast.IndexExpr)
			if !ok {
				return true
			}
			call, ok := index.X.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := selector.X.(*ast.Ident)
			if !ok || pkg.Name != "schedulinglabels" {
				return true
			}
			cases, ok := used[selector.Sel.Name]
			if !ok {
				return true
			}
			key, ok := index.Index.(*ast.BasicLit)
			if !ok || key.Kind != token.STRING {
				return true
			}
			name, err := strconv.Unquote(key.Value)
			Expect(err).ToNot(HaveOccurred())
			cases.Insert(name)
			return true
		})
		selectors := sets.New[string]()
		for name := range scheduling.Selectors("test-nodepool", "us-west-2") {
			selectors.Insert(name)
		}
		requirements := sets.New[string]()
		for name := range scheduling.Requirements("usw2-az1") {
			requirements.Insert(name)
		}
		Expect(sets.List(used["Selectors"])).To(ConsistOf(sets.List(selectors)), "selector cases must have matching e2e consumers")
		Expect(sets.List(used["Requirements"])).To(ConsistOf(sets.List(requirements)), "requirement cases must have matching e2e consumers")
	})
})

func schedulingSpecSource() *ast.File {
	_, filename, _, ok := runtime.Caller(0)
	Expect(ok).To(BeTrue())
	source, err := parser.ParseFile(token.NewFileSet(), filepath.Join(filepath.Dir(filename), "../../../test/suites/scheduling/scheduling.go"), nil, 0)
	Expect(err).ToNot(HaveOccurred())
	return source
}

// A marker is a direct selectors.Insert(v1.Label...) call in the named spec
// body. This checks explicit coverage bookkeeping, not actual AWS execution.
func dedicatedCoverageMarkers(source *ast.File) map[string]sets.Set[string] {
	markers := map[string]sets.Set[string]{}
	ast.Inspect(source, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		spec, ok := call.Fun.(*ast.Ident)
		if !ok || (spec.Name != "It" && spec.Name != "DescribeTable") {
			return true
		}
		title, ok := call.Args[0].(*ast.BasicLit)
		if !ok || title.Kind != token.STRING {
			return true
		}
		body, ok := call.Args[1].(*ast.FuncLit)
		if !ok {
			return true
		}
		name, err := strconv.Unquote(title.Value)
		Expect(err).ToNot(HaveOccurred())
		labels := sets.New[string]()
		for _, stmt := range body.Body.List {
			expr, ok := stmt.(*ast.ExprStmt)
			if !ok {
				continue
			}
			insert, ok := expr.X.(*ast.CallExpr)
			if !ok {
				continue
			}
			method, ok := insert.Fun.(*ast.SelectorExpr)
			if !ok || method.Sel.Name != "Insert" {
				continue
			}
			tracker, ok := method.X.(*ast.Ident)
			if !ok || tracker.Name != "selectors" {
				continue
			}
			for _, arg := range insert.Args {
				label, ok := arg.(*ast.SelectorExpr)
				if !ok {
					continue
				}
				pkg, ok := label.X.(*ast.Ident)
				if ok && pkg.Name == "v1" {
					labels.Insert(label.Sel.Name)
				}
			}
		}
		if len(labels) > 0 {
			markers[name] = labels
		}
		return true
	})
	return markers
}
