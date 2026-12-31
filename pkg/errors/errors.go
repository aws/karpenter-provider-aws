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

package errors

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/sets"
)

// httpStatusCoder mirrors the interface the SDK's own retry policy matches on
// (retry.RetryableHTTPStatusCode) — the transport error types the SDK wraps API errors in are the
// only place the HTTP status code of the failed response survives.
type httpStatusCoder interface {
	error
	HTTPStatusCode() int
}

const (
	launchTemplateNameNotFoundCode                 = "InvalidLaunchTemplateName.NotFoundException"
	launchTemplateIDNotFoundCode                   = "InvalidLaunchTemplateId.NotFound"
	launchTemplateVersionNotFoundCode              = "InvalidLaunchTemplateId.VersionNotFound"
	RunInstancesInvalidParameterValueCode          = "InvalidParameterValue"
	DryRunOperationErrorCode                       = "DryRunOperation"
	UnauthorizedOperationErrorCode                 = "UnauthorizedOperation"
	RateLimitingErrorCode                          = "RequestLimitExceeded"
	ServiceLinkedRoleCreationNotPermittedErrorCode = "AuthFailure.ServiceLinkedRoleCreationNotPermitted"
	InsufficientFreeAddressesInSubnetErrorCode     = "InsufficientFreeAddressesInSubnet"
	MaxFleetCountExceededErrorCode                 = "MaxFleetCountExceeded"
	InvalidUserDataMalformedCode                   = "InvalidUserData.Malformed"
	InvalidCapacityReservationIDMalformedCode      = "InvalidCapacityReservationId.Malformed"
	// SnapshotNotFoundErrorCode is what CreateReplaceRootVolumeTask returns when the account can't create a volume
	// from the image's root snapshot, as for an AMI shared with launch permission only.
	SnapshotNotFoundErrorCode = "InvalidSnapshot.NotFound"
)

var (
	notEnoughFreeAddressesMessages = []string{
		"Not enough free addresses in subnet",
		"There aren't sufficient free Ipv4 addresses or prefixes",
	}

	// This is not an exhaustive list, add to it as needed
	notFoundErrorCodes = sets.New(
		"InvalidCapacityReservationId.NotFound",
		"InvalidInstanceID.NotFound",
		launchTemplateNameNotFoundCode,
		launchTemplateIDNotFoundCode,
		"QueueDoesNotExist",
		"NoSuchEntity",
		"ParameterNotFound",
	)
	launchTemplateNotFoundErrorCodes = sets.New(
		launchTemplateNameNotFoundCode,
		launchTemplateIDNotFoundCode,
		launchTemplateVersionNotFoundCode,
	)
	alreadyExistsErrorCodes = sets.New(
		"EntityAlreadyExists",
		"InvalidLaunchTemplateName.AlreadyExistsException",
	)

	// replaceRootVolumeRejectedErrorCodes are CreateReplaceRootVolumeTask errors a retry can't fix. The prefixes cover
	// the families EC2 returns.
	replaceRootVolumeRejectedErrorCodes = sets.New(
		UnauthorizedOperationErrorCode,
		SnapshotNotFoundErrorCode,
		"OperationNotPermitted",
	)
	replaceRootVolumeRejectedErrorCodePrefixes = []string{"InvalidParameter", "InvalidAMIID."}

	deniedActionPattern = regexp.MustCompile(`not authorized to perform:? (ec2:[A-Za-z]+)`)

	// nonTerminalErrorCodes are codes a request can fail with for reasons unrelated to the request
	// itself, on top of the retryable and throttle codes the SDK already defines. AuthFailure and
	// RequestExpired come from credential or clock skew, PendingVerification from account state, and
	// the launch template codes from a template being garbage collected out from under a caller.
	nonTerminalErrorCodes = sets.New(
		"AuthFailure",
		"RequestExpired",
		"PendingVerification",
		launchTemplateNameNotFoundCode,
		launchTemplateIDNotFoundCode,
		launchTemplateVersionNotFoundCode,
	)

	reservationCapacityExceededErrorCode = "ReservationCapacityExceeded"
	// returned when launching into an interruptible capacity reservation that is being reclaimed
	capacityReservationStateUnavailableErrorCode = "InvalidCapacityReservationState.Unavailable"

	// unfulfillableCapacityErrorCodes signify that capacity is temporarily unable to be launched
	unfulfillableCapacityErrorCodes = sets.New(
		"InsufficientInstanceCapacity",
		"MaxSpotInstanceCountExceeded",
		"VcpuLimitExceeded",
		"UnfulfillableCapacity",
		"Unsupported",
		"InsufficientFreeAddressesInSubnet",
		"MaxFleetCountExceeded",
		"SpotMaxPriceTooLow",
		reservationCapacityExceededErrorCode,
		capacityReservationStateUnavailableErrorCode,
	)
)

// IsNotFound returns true if the err is an AWS error (even if it's
// wrapped) and is a known to mean "not found" (as opposed to a more
// serious or unexpected error)
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return notFoundErrorCodes.Has(apiErr.ErrorCode())
	}
	return false
}

func IgnoreNotFound(err error) error {
	if IsNotFound(err) {
		return nil
	}
	return err
}

func IsAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return alreadyExistsErrorCodes.Has(apiErr.ErrorCode())
	}
	return false
}

func IgnoreAlreadyExists(err error) error {
	if IsAlreadyExists(err) {
		return nil
	}
	return err
}

func IsDryRunError(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return apiErr.ErrorCode() == DryRunOperationErrorCode
	}
	return false
}

func IgnoreDryRunError(err error) error {
	if IsDryRunError(err) {
		return nil
	}
	return err
}

func IsUnauthorizedOperationError(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return apiErr.ErrorCode() == UnauthorizedOperationErrorCode
	}
	return false
}

func IgnoreUnauthorizedOperationError(err error) error {
	if IsUnauthorizedOperationError(err) {
		return nil
	}
	return err
}

// DeniedAction returns the action EC2 named in an UnauthorizedOperation error, or fallback when it named none. It
// keeps only the action, without the resource, so messages built from it are the same across resources.
func DeniedAction(err error, fallback string) string {
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		if m := deniedActionPattern.FindStringSubmatch(apiErr.ErrorMessage()); m != nil {
			return m[1]
		}
	}
	return fallback
}

func IsSnapshotNotFound(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return apiErr.ErrorCode() == SnapshotNotFoundErrorCode
	}
	return false
}

// IsReplaceRootVolumeRejected reports a CreateReplaceRootVolumeTask error that a retry with the same parameters can't
// fix, and returns its code.
func IsReplaceRootVolumeRejected(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
	if !ok {
		return "", false
	}
	code := apiErr.ErrorCode()
	if replaceRootVolumeRejectedErrorCodes.Has(code) || lo.SomeBy(replaceRootVolumeRejectedErrorCodePrefixes, func(p string) bool { return strings.HasPrefix(code, p) }) {
		return code, true
	}
	return "", false
}

func IsInvalidParameterValue(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return apiErr.ErrorCode() == RunInstancesInvalidParameterValueCode
	}
	return false
}

func IsRateLimitedError(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return apiErr.ErrorCode() == RateLimitingErrorCode
	}
	return false
}

func IgnoreRateLimitedError(err error) error {
	if IsRateLimitedError(err) {
		return nil
	}
	return err
}

func IsServerError(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok && apiErr.ErrorFault() == smithy.FaultServer {
		return true
	}
	// EC2's generated deserializers return a smithy.GenericAPIError with no fault set, so the fault
	// check above never matches an EC2 error. Fall back to the status code of the failed response,
	// using the same set the SDK's own retry policy considers retryable.
	if respErr, ok := lo.ErrorsAs[httpStatusCoder](err); ok {
		_, retryable := retry.DefaultRetryableHTTPStatusCodes[respErr.HTTPStatusCode()]
		return retryable
	}
	return false
}

// IsNonTerminalError returns true if err is an AWS API error that a retry can resolve on its own,
// without a change to the request that produced it. Callers that would otherwise treat an error as
// a terminal, user-visible failure should requeue on these instead.
func IsNonTerminalError(err error) bool {
	if err == nil {
		return false
	}
	apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
	if !ok {
		return false
	}
	if _, ok := retry.DefaultRetryableErrorCodes[apiErr.ErrorCode()]; ok {
		return true
	}
	if _, ok := retry.DefaultThrottleErrorCodes[apiErr.ErrorCode()]; ok {
		return true
	}
	return nonTerminalErrorCodes.Has(apiErr.ErrorCode())
}

func IgnoreServerError(err error) error {
	if IsServerError(err) {
		return nil
	}
	return err
}

// ToAPIErrorMessage returns a "<code>: <message>" summary of err when err is, or wraps, an AWS API
// error. The second return value reports whether err was an AWS API error at all.
func ToAPIErrorMessage(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
	if !ok {
		return "", false
	}
	if apiErr.ErrorMessage() == "" {
		return apiErr.ErrorCode(), true
	}
	return fmt.Sprintf("%s: %s", apiErr.ErrorCode(), apiErr.ErrorMessage()), true
}

// IsUnfulfillableCapacity returns true if the Fleet err means capacity is temporarily unavailable for launching. This
// could be due to account limits, insufficient ec2 capacity, etc.
func IsUnfulfillableCapacity(err ec2types.CreateFleetError) bool {
	return unfulfillableCapacityErrorCodes.Has(*err.ErrorCode) || isNotEnoughFreeAddressesInSubnet(err)
}

func IsServiceLinkedRoleCreationNotPermitted(err ec2types.CreateFleetError) bool {
	return *err.ErrorCode == ServiceLinkedRoleCreationNotPermittedErrorCode
}

func IsInsufficientFreeAddressesInSubnet(err ec2types.CreateFleetError) bool {
	return *err.ErrorCode == InsufficientFreeAddressesInSubnetErrorCode || isNotEnoughFreeAddressesInSubnet(err)
}

func isNotEnoughFreeAddressesInSubnet(err ec2types.CreateFleetError) bool {
	return lo.FromPtr(err.ErrorCode) == RunInstancesInvalidParameterValueCode && hasNotEnoughFreeAddressesMessage(lo.FromPtr(err.ErrorMessage))
}

func hasNotEnoughFreeAddressesMessage(msg string) bool {
	return lo.ContainsBy(notEnoughFreeAddressesMessages, func(m string) bool { return strings.Contains(msg, m) })
}

// IsSpreadPlacementGroupLimitError returns true if the fleet error indicates that
// the 7-instance-per-AZ limit for a spread placement group has been reached.
// EC2 returns this as an InsufficientInstanceCapacity error with the message:
// "You've reached the limit of instances in this spread placement group. A spread
// placement group can have up to seven instances per Availability Zone."
func IsSpreadPlacementGroupLimitError(err ec2types.CreateFleetError) bool {
	return err.ErrorMessage != nil && strings.Contains(*err.ErrorMessage, "limit of instances in this spread placement group")
}

// IsReservationCapacityExceeded returns true if the fleet error means there is no remaining capacity for the provided
// capacity reservation.
func IsReservationCapacityExceeded(err ec2types.CreateFleetError) bool {
	return *err.ErrorCode == reservationCapacityExceededErrorCode
}

func IsLaunchTemplateNotFound(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return launchTemplateNotFoundErrorCodes.Has(apiErr.ErrorCode())
	}
	return false
}

func IsInstanceProfileNotFound(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return apiErr.ErrorCode() == RunInstancesInvalidParameterValueCode && strings.Contains(apiErr.ErrorMessage(), "Invalid IAM Instance Profile name")
	}
	return false
}

func IsUserDataTooLarge(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return apiErr.ErrorCode() == InvalidUserDataMalformedCode && strings.Contains(apiErr.ErrorMessage(), "User data is limited to")
	}
	return false
}

// ToReasonMessage converts an instance launch error into a well-known condition reason
// and well-known condition message that can be used for launch failure classification
// nolint:gocyclo
func ToReasonMessage(err error) (string, string) {
	if strings.Contains(err.Error(), "AuthFailure.ServiceLinkedRoleCreationNotPermitted") {
		return "SpotSLRCreationFailed", "User does not have sufficient permission to create the Spot ServiceLinkedRole to launch spot instances"
	}
	if strings.Contains(err.Error(), "UnauthorizedOperation") || strings.Contains(err.Error(), "AccessDenied") || strings.Contains(err.Error(), "AuthFailure") {
		if strings.Contains(err.Error(), "with an explicit deny in a permissions boundary") {
			return "Unauthorized", "User is not authorized to perform this operation due to a permission boundary"
		}
		if strings.Contains(err.Error(), "with an explicit deny in a service control policy") {
			return "Unauthorized", "User is not authorized to perform this operation due to a service control policy"
		}
		if strings.Contains(err.Error(), "Not authorized for images") {
			return "AMIAuthorizationFailure", "User is not authorized for AMI used in instance launch"
		}
		return "Unauthorized", "User is not authorized to perform this operation because no identity-based policy allows it"
	}
	if strings.Contains(err.Error(), "InvalidParameter") && strings.Contains(err.Error(), "belong to different networks") {
		return "SecurityGroupSubnetVPCMismatch", "Security groups and subnets must be in the same VPC."
	}
	if strings.Contains(err.Error(), "iamInstanceProfile.name is invalid") {
		return "InstanceProfileNameInvalid", "Instance profile name used from EC2NodeClass status does not exist"
	}
	if lo.SomeBy(launchTemplateNotFoundErrorCodes.UnsortedList(), func(code string) bool { return strings.Contains(err.Error(), code) }) {
		return "LaunchTemplateNotFound", "Launch template used for instance launch wasn't found"
	}
	if strings.Contains(err.Error(), "User data is limited to") {
		return "UserDataSizeLimitExceeded", "Rendered user data exceeds the EC2 user data size limit"
	}
	if strings.Contains(err.Error(), "InvalidAMIID.Malformed") {
		return "InvalidAMIID", "AMI used for instance launch is invalid"
	}
	if strings.Contains(err.Error(), "InvalidAMIID.NotFound") {
		return "AMINotFound", "AMI used for instance launch either does not exist or you don't have permissions to use it"
	}
	if strings.Contains(err.Error(), "RequestLimitExceeded") {
		return "RequestLimitExceeded", "Request limit exceeded"
	}
	if strings.Contains(err.Error(), "InternalError") {
		return "InternalError", "An internal error has occurred"
	}
	if strings.Contains(err.Error(), "VolumeTypeNotAvailableInZone") {
		return "VolumeTypeNotAvailableInZone", "An EBS volume type in blockDeviceMappings is not supported in the selected zone"
	}
	if strings.Contains(err.Error(), "not eligible for Free Tier") {
		return "FreeTierIneligible", "The specified instance type is not eligible for Free Tier"
	}
	// ICE Errors come last in this list because we should return a generic ICE error if all of the errors that are returned from
	// fleet are ICE errors
	if strings.Contains(err.Error(), "MaxFleetCountExceeded") {
		return "FleetQuotaExceeded", "A fleet launch was requested but this would exceed your fleet request quota"
	}
	if strings.Contains(err.Error(), "PendingVerification") {
		return "AccountPendingVerification", "An instance launch was requested but the request for launching resources in this region is still being verified"
	}
	if strings.Contains(err.Error(), "MaxSpotInstanceCountExceeded") {
		return "SpotQuotaExceeded", "A spot instance launch was requested but this would exceed your spot instance quota"
	}
	if strings.Contains(err.Error(), "VcpuLimitExceeded") {
		return "VCPULimitExceeded", "An instance was requested that would exceed your VCPU quota"
	}
	if strings.Contains(err.Error(), "InsufficientFreeAddressesInSubnet") || hasNotEnoughFreeAddressesMessage(err.Error()) {
		return "InsufficientFreeAddressesInSubnet", "There are not enough free IP addresses to launch an instance in this subnet"
	}
	return "LaunchFailed", "Instance launch failed"
}
