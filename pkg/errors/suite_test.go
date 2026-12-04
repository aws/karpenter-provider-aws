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
	"github.com/samber/lo"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
)

func TestErrors(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Errors")
}

const (
	// EC2's wording on the launch path, captured verbatim from a live run against a subnet
	// fragmented to zero free aligned /28 blocks.
	prefixExhaustionMessage = "There aren't sufficient free Ipv4 addresses or prefixes"
	// A different InvalidParameterValue rejection, already handled elsewhere in this package.
	unrelatedInvalidParameterMessage = "Invalid IAM Instance Profile name"
)

func fleetError(code, message string) ec2types.CreateFleetError {
	err := ec2types.CreateFleetError{ErrorCode: lo.ToPtr(code)}
	if message != "" {
		err.ErrorMessage = lo.ToPtr(message)
	}
	return err
}

var _ = Describe("IsInsufficientFreeIpv4AddressesOrPrefixes", func() {
	It("should match the launch-path prefix exhaustion error", func() {
		Expect(awserrors.IsInsufficientFreeIpv4AddressesOrPrefixes(
			fleetError("InvalidParameterValue", prefixExhaustionMessage))).To(BeTrue())
	})
	It("should not match a different InvalidParameterValue rejection", func() {
		Expect(awserrors.IsInsufficientFreeIpv4AddressesOrPrefixes(
			fleetError("InvalidParameterValue", unrelatedInvalidParameterMessage))).To(BeFalse())
	})
	It("should not match when the message is absent", func() {
		Expect(awserrors.IsInsufficientFreeIpv4AddressesOrPrefixes(
			fleetError("InvalidParameterValue", ""))).To(BeFalse())
	})
	It("should not match the same message under a different error code", func() {
		Expect(awserrors.IsInsufficientFreeIpv4AddressesOrPrefixes(
			fleetError("InsufficientInstanceCapacity", prefixExhaustionMessage))).To(BeFalse())
	})
})

var _ = Describe("IsUnfulfillableCapacity", func() {
	It("should not widen to launch-path prefix exhaustion", func() {
		// Regression guard. IsUnfulfillableCapacity is called on every fleet error with no
		// opt-in gate and keys offerings by (capacityType, instanceType, zone), so routing
		// this error through it also suppresses healthy subnets in the same zone.
		Expect(awserrors.IsUnfulfillableCapacity(
			fleetError("InvalidParameterValue", prefixExhaustionMessage))).To(BeFalse())
	})
	It("should not treat every InvalidParameterValue as unfulfillable capacity", func() {
		Expect(awserrors.IsUnfulfillableCapacity(
			fleetError("InvalidParameterValue", unrelatedInvalidParameterMessage))).To(BeFalse())
	})
	It("should still treat subnet address exhaustion as unfulfillable capacity", func() {
		Expect(awserrors.IsUnfulfillableCapacity(
			fleetError("InsufficientFreeAddressesInSubnet", ""))).To(BeTrue())
	})
})
