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

package amifamily_test

import (
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/test"
)

// instanceTypeWithIPLimit builds the minimum instance type ResolvePreAttach reads: the
// EC2 Ipv4AddressesPerInterface value, published as a label by the instance type provider.
// Pass 0 to model an instance type for which the label is absent.
func instanceTypeWithIPLimit(name string, ipv4PerInterface int64) *corecloudprovider.InstanceType {
	reqs := scheduling.NewRequirements()
	if ipv4PerInterface > 0 {
		reqs.Add(scheduling.NewRequirement(v1.LabelInstanceIPv4AddressesPerInterface,
			corev1.NodeSelectorOpIn, strconv.FormatInt(ipv4PerInterface, 10)))
	}
	return &corecloudprovider.InstanceType{Name: name, Requirements: reqs}
}

func nodeClaimRequestingPods(n int64) *karpv1.NodeClaim {
	return &karpv1.NodeClaim{
		Spec: karpv1.NodeClaimSpec{
			Resources: karpv1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourcePods: *resource.NewQuantity(n, resource.DecimalSI),
				},
			},
		},
	}
}

var _ = Describe("PodNetworking ResolvePreAttach", func() {
	var nc *v1.EC2NodeClass
	// c6i.2xlarge: 15 IPv4 per interface, so 14 secondary addresses on the primary ENI.
	const c6i2xlargeIPv4PerInterface = 15 // 14 usable secondary addresses

	BeforeEach(func() {
		nc = test.EC2NodeClass()
	})

	It("returns nil when podNetworking is absent, so the reactive path is untouched", func() {
		Expect(amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(30), instanceTypeWithIPLimit("c6i.2xlarge", c6i2xlargeIPv4PerInterface), false)).To(BeNil())
	})
	It("returns nil when mode is Reactive", func() {
		nc.Spec.PodNetworking = &v1.PodNetworking{Mode: v1.PodNetworkingModeReactive}
		Expect(amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(30), instanceTypeWithIPLimit("c6i.2xlarge", c6i2xlargeIPv4PerInterface), false)).To(BeNil())
	})
	It("returns nil when the NodeClaim carries no pods request", func() {
		nc.Spec.PodNetworking = &v1.PodNetworking{Mode: v1.PodNetworkingModeSimulationSized}
		Expect(amifamily.ResolvePreAttach(nc, &karpv1.NodeClaim{}, instanceTypeWithIPLimit("c6i.2xlarge", c6i2xlargeIPv4PerInterface), false)).To(BeNil())
	})
	It("returns nil when the hostNetwork allowance consumes the whole prediction", func() {
		nc.Spec.PodNetworking = &v1.PodNetworking{
			Mode:                    v1.PodNetworkingModeSimulationSized,
			HostNetworkPodAllowance: lo.ToPtr[int32](9),
		}
		Expect(amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(9), instanceTypeWithIPLimit("c6i.2xlarge", c6i2xlargeIPv4PerInterface), false)).To(BeNil())
	})
	It("returns nil when the instance type publishes no per-interface IP limit", func() {
		nc.Spec.PodNetworking = &v1.PodNetworking{Mode: v1.PodNetworkingModeSimulationSized}
		Expect(amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(30), instanceTypeWithIPLimit("unknown.type", 0), false)).To(BeNil())
	})

	DescribeTable("secondary-IP sizing",
		func(predicted int64, allowance, quantum int32, limit int64, expected int32) {
			nc.Spec.PodNetworking = &v1.PodNetworking{
				Mode:                    v1.PodNetworkingModeSimulationSized,
				Unit:                    v1.PodNetworkingUnitSecondaryIP,
				Quantum:                 lo.ToPtr(quantum),
				HostNetworkPodAllowance: lo.ToPtr(allowance),
			}
			pa := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(predicted), instanceTypeWithIPLimit("test", limit), false)
			Expect(pa).ToNot(BeNil())
			Expect(pa.PrefixCount).To(BeNil())
			Expect(lo.FromPtr(pa.SecondaryIPCount)).To(Equal(expected))
		},
		Entry("39 predicted less 9 hostNetwork daemons, clipped at 14", int64(39), int32(9), int32(1), int64(c6i2xlargeIPv4PerInterface), int32(14)),
		Entry("quantum 1 is exact", int64(10), int32(0), int32(1), int64(65), int32(10)),
		Entry("quantum 8 rounds 10 up to 16", int64(10), int32(0), int32(8), int64(65), int32(16)),
		Entry("quantum 8 leaves an exact multiple alone", int64(16), int32(0), int32(8), int64(65), int32(16)),
		Entry("the per-interface limit clips the quantum", int64(60), int32(0), int32(8), int64(15), int32(14)),
		Entry("allowance is subtracted before quantising", int64(20), int32(8), int32(8), int64(65), int32(16)),
	)

	DescribeTable("prefix sizing",
		func(predicted int64, allowance int32, limit int64, expected int32) {
			nc.Spec.PodNetworking = &v1.PodNetworking{
				Mode:                    v1.PodNetworkingModeSimulationSized,
				Unit:                    v1.PodNetworkingUnitPrefix,
				HostNetworkPodAllowance: lo.ToPtr(allowance),
			}
			pa := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(predicted), instanceTypeWithIPLimit("test", limit), false)
			Expect(pa).ToNot(BeNil())
			Expect(pa.SecondaryIPCount).To(BeNil())
			Expect(lo.FromPtr(pa.PrefixCount)).To(Equal(expected))
		},
		Entry("1 pod needs 1 prefix", int64(1), int32(0), int64(c6i2xlargeIPv4PerInterface), int32(1)),
		Entry("16 pods need 1 prefix", int64(16), int32(0), int64(c6i2xlargeIPv4PerInterface), int32(1)),
		Entry("17 pods need 2 prefixes", int64(17), int32(0), int64(c6i2xlargeIPv4PerInterface), int32(2)),
		// Quantum is ignored in prefix mode; the 16-address prefix is the quantum. This is
		// why prefix mode generates at most ceil(maxPods/16) distinct launch templates.
		Entry("110 pods need 7 prefixes", int64(110), int32(0), int64(c6i2xlargeIPv4PerInterface), int32(7)),
		Entry("the per-interface prefix limit clips", int64(1000), int32(0), int64(c6i2xlargeIPv4PerInterface), int32(14)),
		Entry("39 less 9 is 30, so 2 prefixes", int64(39), int32(9), int64(c6i2xlargeIPv4PerInterface), int32(2)),
	)

	It("ignores quantum in prefix mode", func() {
		nc.Spec.PodNetworking = &v1.PodNetworking{
			Mode:    v1.PodNetworkingModeSimulationSized,
			Unit:    v1.PodNetworkingUnitPrefix,
			Quantum: lo.ToPtr[int32](256),
		}
		pa := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(17), instanceTypeWithIPLimit("test", 15), false)
		Expect(lo.FromPtr(pa.PrefixCount)).To(Equal(int32(2)))
	})
	Context("fallback when no subnet can serve a prefix", func() {
		BeforeEach(func() {
			nc.Spec.PodNetworking = &v1.PodNetworking{
				Mode:    v1.PodNetworkingModeSimulationSized,
				Unit:    v1.PodNetworkingUnitPrefix,
				Quantum: lo.ToPtr[int32](1),
			}
		})
		It("requests prefixes while a prefix is still available", func() {
			pa := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(20), instanceTypeWithIPLimit("test", 65), false)
			Expect(lo.FromPtr(pa.PrefixCount)).To(Equal(int32(2)))
			Expect(pa.SecondaryIPCount).To(BeNil())
		})
		It("requests secondary addresses instead once no prefix is available", func() {
			pa := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(20), instanceTypeWithIPLimit("test", 65), true)
			Expect(pa.PrefixCount).To(BeNil())
			Expect(lo.FromPtr(pa.SecondaryIPCount)).To(Equal(int32(20)))
		})
		It("clips the fallback count at the per-interface limit", func() {
			pa := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(60), instanceTypeWithIPLimit("test", 15), true)
			Expect(lo.FromPtr(pa.SecondaryIPCount)).To(Equal(int32(14)))
		})
		It("subtracts the hostNetwork allowance before sizing the fallback", func() {
			nc.Spec.PodNetworking.HostNetworkPodAllowance = lo.ToPtr[int32](9)
			pa := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(39), instanceTypeWithIPLimit("test", 65), true)
			Expect(lo.FromPtr(pa.SecondaryIPCount)).To(Equal(int32(30)))
		})
		It("changes nothing for a NodeClass already on the secondary-IP unit", func() {
			nc.Spec.PodNetworking.Unit = v1.PodNetworkingUnitSecondaryIP
			signalled := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(20), instanceTypeWithIPLimit("test", 65), true)
			quiet := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(20), instanceTypeWithIPLimit("test", 65), false)
			Expect(signalled).To(Equal(quiet))
			Expect(lo.FromPtr(signalled.SecondaryIPCount)).To(Equal(int32(20)))
		})
		It("returns nil for a NodeClass that never opted in, whatever the signal says", func() {
			nc.Spec.PodNetworking = nil
			Expect(amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(20), instanceTypeWithIPLimit("test", 65), true)).To(BeNil())
			nc.Spec.PodNetworking = &v1.PodNetworking{Mode: v1.PodNetworkingModeReactive, Unit: v1.PodNetworkingUnitPrefix}
			Expect(amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(20), instanceTypeWithIPLimit("test", 65), true)).To(BeNil())
		})
	})

	It("treats quantum 0 as 1 rather than dividing by zero", func() {
		nc.Spec.PodNetworking = &v1.PodNetworking{
			Mode:    v1.PodNetworkingModeSimulationSized,
			Unit:    v1.PodNetworkingUnitSecondaryIP,
			Quantum: lo.ToPtr[int32](0),
		}
		pa := amifamily.ResolvePreAttach(nc, nodeClaimRequestingPods(7), instanceTypeWithIPLimit("test", 65), false)
		Expect(lo.FromPtr(pa.SecondaryIPCount)).To(Equal(int32(7)))
	})
})
