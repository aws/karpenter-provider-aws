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

package rootvolume

import (
	"strings"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
)

// Reasons UnsupportedReason returns, one per requirement EC2 places on CreateReplaceRootVolumeTask.
const (
	ReasonInstanceNotRunning   = "InstanceNotRunning"
	ReasonBareMetal            = "BareMetal"
	ReasonInstanceProductCodes = "InstanceProductCodes"
	ReasonInstanceNitroTPM     = "InstanceNitroTPM"
	ReasonBootMode             = "BootMode"
	ReasonENA                  = "ENA"
	ReasonSriovNet             = "SriovNet"
	ReasonUsageOperation       = "UsageOperation"
)

const sriovNetSupportSimple = "simple"

// UnsupportedImageReason returns the first requirement the image fails whatever the instance, or "".
func UnsupportedImageReason(image amifamily.AMI) v1.InPlaceUpgradeReason {
	switch {
	case image.HasProductCodes:
		return v1.InPlaceUpgradeReasonProductCodes
	case image.RootSnapshotID == "":
		return v1.InPlaceUpgradeReasonSnapshotNotReadable
	}
	return ""
}

// UnsupportedReason returns the first EC2 requirement the instance and image fail, or "" when EC2 accepts the
// replacement.
func UnsupportedReason(inst *instance.Instance, image amifamily.AMI) string {
	if reason := unsupportedInstanceReason(inst); reason != "" {
		return reason
	}
	switch {
	case bootModeConflicts(image.BootMode, inst.BootMode):
		return ReasonBootMode
	// EC2 refuses to replace the root volume of a NitroTPM instance from an AMI without NitroTPM. Every other
	// combination is allowed.
	case inst.TpmSupport != "" && image.TpmSupport != ec2types.TpmSupportValuesV20:
		return ReasonInstanceNitroTPM
	case inst.EnaSupport && !image.EnaSupport:
		return ReasonENA
	case inst.SriovNetSupport == sriovNetSupportSimple && image.SriovNetSupport != sriovNetSupportSimple:
		return ReasonSriovNet
	case billingDiffers(image.UsageOperation, inst.UsageOperation):
		return ReasonUsageOperation
	}
	return ""
}

func unsupportedInstanceReason(inst *instance.Instance) string {
	switch {
	case inst.State != ec2types.InstanceStateNameRunning:
		return ReasonInstanceNotRunning
	case isBareMetal(inst.Type):
		return ReasonBareMetal
	case len(inst.ProductCodes) > 0:
		return ReasonInstanceProductCodes
	}
	return ""
}

// isBareMetal reports whether EC2 refuses root volume replacement for the instance type. The SDK has no enum for it;
// bare metal is only a DescribeInstanceTypes field, and every bare metal type has ".metal" in its name.
func isBareMetal(instanceType ec2types.InstanceType) bool {
	return strings.Contains(string(instanceType), ".metal")
}

// bootModeConflicts reports whether EC2 refuses the image's boot mode for the instance. EC2 keeps the instance's boot
// mode. An AMI that requires uefi or legacy-bios must match it; uefi-preferred or an unset boot mode boots in the
// instance's current mode.
func bootModeConflicts(image ec2types.BootModeValues, current ec2types.InstanceBootModeValues) bool {
	return (image == ec2types.BootModeValuesUefi || image == ec2types.BootModeValuesLegacyBios) && string(image) != string(current)
}

// billingDiffers reports whether the image's billing code differs from the instance's, which EC2 refuses. A code
// missing on either side is left to EC2, which refuses the create if they differ, and the drained node is replaced.
func billingDiffers(image, inst string) bool {
	return image != "" && inst != "" && image != inst
}
