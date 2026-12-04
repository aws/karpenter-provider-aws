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

package errors_test

import (
	"testing"

	"github.com/aws/smithy-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
)

func TestErrors(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Errors")
}

var _ = Describe("Launch template not-found errors", func() {
	DescribeTable("should classify the launch template not-found codes",
		func(code string, notFound bool) {
			err := &smithy.GenericAPIError{Code: code, Message: "message"}
			Expect(awserrors.IsLaunchTemplateNotFound(err)).To(BeTrue())
			Expect(awserrors.IsNotFound(err)).To(Equal(notFound))
			reason, _ := awserrors.ToReasonMessage(err)
			Expect(reason).To(Equal("LaunchTemplateNotFound"))
		},
		Entry("missing template by name", "InvalidLaunchTemplateName.NotFoundException", true),
		Entry("missing template by ID", "InvalidLaunchTemplateId.NotFound", true),
		// The template still exists, so deletes must not ignore this code
		Entry("missing version", "InvalidLaunchTemplateId.VersionNotFound", false),
	)
})
