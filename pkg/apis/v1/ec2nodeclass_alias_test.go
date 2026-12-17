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

package v1_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

var _ = Describe("Alias", func() {
	DescribeTable("should parse the family and version of an alias",
		func(alias, family, version string) {
			nodeClass := &v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{AMISelectorTerms: []v1.AMISelectorTerm{{Alias: alias}}}}
			Expect(nodeClass.Alias()).To(Equal(&v1.Alias{Family: family, Version: version}))
			Expect(nodeClass.AMIFamily()).To(Equal(family))
		},
		Entry("al2", "al2@latest", v1.AMIFamilyAL2, "latest"),
		Entry("al2023", "al2023@v20240807", v1.AMIFamilyAL2023, "v20240807"),
		Entry("bottlerocket", "bottlerocket@v1.20.4", v1.AMIFamilyBottlerocket, "v1.20.4"),
		Entry("windows2019", "windows2019@latest", v1.AMIFamilyWindows2019, "latest"),
		Entry("windows2022", "windows2022@latest", v1.AMIFamilyWindows2022, "latest"),
		Entry("windows2025", "windows2025@latest", v1.AMIFamilyWindows2025, "latest"),
	)
	It("should parse every alias family the CRD accepts", func() {
		crd, err := os.ReadFile("../crds/karpenter.k8s.aws_ec2nodeclasses.yaml")
		Expect(err).ToNot(HaveOccurred())
		match := regexp.MustCompile(`self\.split\('@'\)\[0\] in \[([^\]]+)\]`).FindSubmatch(crd)
		Expect(match).ToNot(BeNil())
		var accepted []string
		for _, family := range strings.Split(string(match[1]), ",") {
			accepted = append(accepted, strings.Trim(family, "' "))
		}
		var parsed []string
		for _, family := range v1.AliasAMIFamilies {
			parsed = append(parsed, strings.ToLower(family))
		}
		Expect(parsed).To(ConsistOf(accepted))
	})
})

func BenchmarkAMIFamily(b *testing.B) {
	nodeClass := &v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{AMISelectorTerms: []v1.AMISelectorTerm{{Alias: "bottlerocket@latest"}}}}
	b.ReportAllocs()
	for b.Loop() {
		_ = nodeClass.AMIFamily()
	}
}
