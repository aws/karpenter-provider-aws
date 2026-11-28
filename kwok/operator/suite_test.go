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

package operator_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	kwokv1alpha1 "sigs.k8s.io/karpenter/kwok/apis/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/labels"
	"sigs.k8s.io/karpenter/pkg/labels/labelstest"

	"github.com/aws/karpenter-provider-aws/kwok/operator"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

func TestOperator(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "KWOK Operator")
}

var _ = Describe("LabelOptions", func() {
	It("should register the AWS and core kwok options together", func() {
		// labelstest.Register fails the spec if the lists overlap or are otherwise invalid.
		labelstest.Register(GinkgoTB(), operator.LabelOptions()...)
		Expect(labels.IsWellKnown(v1.LabelInstanceFamily)).To(BeTrue())
		Expect(labels.IsWellKnown(kwokv1alpha1.InstanceFamilyLabelKey)).To(BeTrue())
	})
})
