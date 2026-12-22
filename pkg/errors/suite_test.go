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

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"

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

var _ = Describe("Volume type not available in zone errors", func() {
	It("should map to a VolumeTypeNotAvailableInZone reason and not be treated as ICE", func() {
		err := &smithy.GenericAPIError{Code: "VolumeTypeNotAvailableInZone", Message: "Instance launch can not be fulfilled as 'gp3a' volumes are not supported in this zone."}
		reason, message := awserrors.ToReasonMessage(err)
		Expect(reason).To(Equal("VolumeTypeNotAvailableInZone"))
		Expect(message).To(ContainSubstring("blockDeviceMappings"))
		Expect(awserrors.IsUnfulfillableCapacity(ec2types.CreateFleetError{ErrorCode: lo.ToPtr("VolumeTypeNotAvailableInZone")})).To(BeFalse())
	})
})
