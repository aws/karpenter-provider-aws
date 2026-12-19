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

package utils_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/test/registration"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

func TestUtils(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Utils Suite")
}

var _ = Describe("GetNodeClassHash", func() {
	It("should return formatted hash with UID and Generation", func() {
		nodeClass := &v1.EC2NodeClass{
			ObjectMeta: metav1.ObjectMeta{
				UID:        "test-uid-123",
				Generation: 5,
			},
		}
		hash := utils.GetNodeClassHash(nodeClass)
		Expect(hash).To(Equal("test-uid-123-5"))
	})
})

var _ = Describe("GetTags", func() {
	It("should key the NodePool and EC2NodeClass tags by the tag keys, not the label keys", func() {
		tagKeys := registration.CurrentTagKeys()
		tagKeys.NodePool, tagKeys.NodeClass = "example.com/nodepool", "example.com/nodeclass"
		registration.SetTagKeys(GinkgoTB(), tagKeys)

		nodeClass := &v1.EC2NodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
		nodeClaim := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{karpv1.NodePoolLabelKey: "pool"}}}
		tags, err := utils.GetTags(nodeClass, nodeClaim, "cluster")
		Expect(err).ToNot(HaveOccurred())
		Expect(tags).To(HaveKeyWithValue("example.com/nodepool", "pool"))
		Expect(tags).To(HaveKeyWithValue("example.com/nodeclass", "default"))
		Expect(tags).ToNot(HaveKey(karpv1.NodePoolLabelKey))
		Expect(tags).ToNot(HaveKey(v1.LabelNodeClass))
	})
})
