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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/labels"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/test/registration"
)

var _ = Describe("Register", func() {
	const domain = "example.com"
	// rebased returns the AWS label options with the AWS domain rebased, as a downstream build does, so keys derived
	// from them can only come from the bound vars.
	rebased := func() []labels.Option {
		opts := v1.LabelOptions()
		for i := range opts {
			if opts[i].Domain == apis.Group {
				opts[i].Domain = domain
			}
			if rest, ok := strings.CutPrefix(opts[i].Key, apis.Group+"/"); ok {
				opts[i].Key = domain + "/" + rest
			}
		}
		return opts
	}
	custom := v1.TagKeys{
		NodePool:                 "example.com/nodepool",
		NodeClass:                "example.com/nodeclass",
		NodeClaim:                "example.com/nodeclaim",
		EKSClusterName:           "example:cluster-name",
		LaunchTemplateNamePrefix: "example.com",
	}

	It("should insert the registered reserved capacity labels and write the tag keys", func() {
		before := cloudprovider.ReservedCapacityLabels.Clone()
		registration.Register(GinkgoTB(), rebased(), custom)

		Expect(cloudprovider.ReservedCapacityLabels.Difference(before)).To(Equal(sets.New(domain+"/capacity-reservation-id", domain+"/capacity-reservation-type")))
		Expect(cloudprovider.ReservationIDLabel).To(Equal(domain + "/capacity-reservation-id"))
		Expect(registration.CurrentTagKeys()).To(Equal(custom))
	})
	It("should fail a second call and change nothing", func() {
		registration.Register(GinkgoTB(), v1.LabelOptions(), custom)
		reserved := cloudprovider.ReservedCapacityLabels.Clone()

		Expect(v1.Register(rebased(), v1.DefaultTagKeys())).To(MatchError(ContainSubstring("already called")))
		Expect(registration.CurrentTagKeys()).To(Equal(custom))
		Expect(cloudprovider.ReservedCapacityLabels).To(Equal(reserved))
		Expect(v1.LabelNodeClass).To(Equal(apis.Group + "/ec2nodeclass"))
	})
	It("should leave the tag keys alone when the label options are rebased", func() {
		registration.Register(GinkgoTB(), rebased(), v1.DefaultTagKeys())

		Expect(v1.LabelNodeClass).To(Equal(domain + "/ec2nodeclass"))
		Expect(v1.NodeClassTagKey).To(Equal(apis.Group + "/ec2nodeclass"))
		Expect(registration.CurrentTagKeys()).To(Equal(v1.DefaultTagKeys()))
	})
})

// NodeClaims have no runtime validation in Go, so admission is their only label check. Like NodePools, it leaves
// eks.amazonaws.com open for a co-installed EKS Auto Mode.
var _ = Describe("NodeClaim CEL/Validation", func() {
	nodeClaim := func(key string) *karpv1.NodeClaim {
		return coretest.NodeClaim(karpv1.NodeClaim{Spec: karpv1.NodeClaimSpec{
			NodeClassRef: &karpv1.NodeClassReference{Group: apis.Group, Kind: "EC2NodeClass", Name: "default"},
			Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{Key: key, Operator: corev1.NodeSelectorOpIn, Values: []string{"auto"}}},
		}})
	}
	It("should admit eks.amazonaws.com keys, but not unregistered keys in the AWS domain", func() {
		Expect(env.Client.Create(ctx, nodeClaim("eks.amazonaws.com/compute-type"))).To(Succeed())
		Expect(env.Client.Create(ctx, nodeClaim(apis.Group+"/unknown"))).To(MatchError(ContainSubstring(`label domain "karpenter.k8s.aws" is restricted`)))
	})
})
