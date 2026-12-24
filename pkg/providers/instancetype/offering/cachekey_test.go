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

package offering

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

func TestOffering(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Offering")
}

func instanceType(name string, zones, capacityTypes []string) *cloudprovider.InstanceType {
	return &cloudprovider.InstanceType{
		Name: name,
		Requirements: scheduling.NewRequirements(
			scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zones...),
			scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, capacityTypes...),
		),
	}
}

func keyBuilder() *cacheKeyBuilder {
	return newCacheKeyBuilder(&v1.EC2NodeClass{}, []v1.ZoneInfo{{Zone: "test-zone-1a", SubnetIDs: []string{"subnet-a"}}}, sets.New[string](), nil)
}

var _ = Describe("cacheKeyFromInstanceType", func() {
	It("should not depend on zone or capacity type order", func() {
		b := keyBuilder()
		Expect(b.cacheKeyFromInstanceType(instanceType("m5.large", []string{"a", "b", "c"}, []string{"spot", "on-demand"}))).
			To(Equal(b.cacheKeyFromInstanceType(instanceType("m5.large", []string{"c", "a", "b"}, []string{"on-demand", "spot"}))))
	})
	DescribeTable("should change when an input changes",
		func(name string, zones, capacityTypes []string) {
			b := keyBuilder()
			base := b.cacheKeyFromInstanceType(instanceType("m5.large", []string{"a", "b"}, []string{"on-demand"}))
			Expect(b.cacheKeyFromInstanceType(instanceType(name, zones, capacityTypes))).ToNot(Equal(base))
		},
		Entry("instance type name", "m5.xlarge", []string{"a", "b"}, []string{"on-demand"}),
		Entry("zone added", "m5.large", []string{"a", "b", "c"}, []string{"on-demand"}),
		Entry("zone removed", "m5.large", []string{"a"}, []string{"on-demand"}),
		Entry("zone swapped", "m5.large", []string{"a", "c"}, []string{"on-demand"}),
		Entry("no zones", "m5.large", []string{}, []string{"on-demand"}),
		Entry("capacity type added", "m5.large", []string{"a", "b"}, []string{"on-demand", "spot"}),
		Entry("capacity type swapped", "m5.large", []string{"a", "b"}, []string{"spot"}),
		Entry("reserved capacity", "m5.large", []string{"a", "b"}, []string{"reserved"}),
	)
	It("should change when the node class inputs change", func() {
		it := instanceType("m5.large", []string{"a"}, []string{"on-demand"})
		other := newCacheKeyBuilder(&v1.EC2NodeClass{}, []v1.ZoneInfo{{Zone: "test-zone-1a", SubnetIDs: []string{"subnet-b"}}}, sets.New[string](), nil)
		Expect(keyBuilder().cacheKeyFromInstanceType(it)).ToNot(Equal(other.cacheKeyFromInstanceType(it)))
	})
})

func BenchmarkCacheKeyFromInstanceType(b *testing.B) {
	kb := keyBuilder()
	it := instanceType("m5.large", []string{"test-zone-1a", "test-zone-1b", "test-zone-1c"}, []string{"on-demand", "spot"})
	b.ReportAllocs()
	for b.Loop() {
		_ = kb.cacheKeyFromInstanceType(it)
	}
}
