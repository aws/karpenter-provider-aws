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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/test/registration"
)

var _ = Describe("TagKeys", func() {
	BeforeEach(func() {
		registration.SetTagKeys(GinkgoTB(), v1.TagKeys{
			NodePool:                 "example.com/nodepool",
			NodeClass:                "example.com/nodeclass",
			NodeClaim:                "example.com/nodeclaim",
			EKSClusterName:           "example:cluster-name",
			LaunchTemplateNamePrefix: "example.com",
		})
	})

	It("should restrict the tag keys the tag-key vars hold", func() {
		restricted := func(key string) bool {
			for _, p := range v1.RestrictedTagPatterns() {
				if p.MatchString(key) {
					return true
				}
			}
			return false
		}
		for _, key := range []string{"example.com/nodepool", "example.com/nodeclass", "example.com/nodeclaim", "example:cluster-name", "kubernetes.io/cluster/test"} {
			Expect(restricted(key)).To(BeTrue(), key)
		}
		for _, key := range []string{"karpenter.sh/nodepool", "karpenter.k8s.aws/ec2nodeclass", "karpenter.sh/nodeclaim", "eks:eks-cluster-name"} {
			Expect(restricted(key)).To(BeFalse(), key)
		}
	})
	It("should key the instance profile's EC2NodeClass tag by the tag key, not the label key", func() {
		nodeClass := &v1.EC2NodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
		tags := nodeClass.InstanceProfileTags("cluster", "us-west-2")
		Expect(tags).To(HaveKeyWithValue("example.com/nodeclass", "default"))
		Expect(tags).ToNot(HaveKey(v1.LabelNodeClass))
	})
})
