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

package rootvolume_test

import (
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Requirements", func() {
	// supported is an instance and image every requirement accepts.
	supported := func() (*instance.Instance, amifamily.AMI) {
		return &instance.Instance{
				State:          ec2types.InstanceStateNameRunning,
				Type:           "m5.large",
				BootMode:       ec2types.InstanceBootModeValuesUefi,
				EnaSupport:     true,
				UsageOperation: "RunInstances",
			}, amifamily.AMI{
				AmiID:          "ami-target",
				EnaSupport:     true,
				UsageOperation: "RunInstances",
				RootSnapshotID: "snap-target",
			}
	}
	DescribeTable("UnsupportedReason",
		func(change func(*instance.Instance, *amifamily.AMI), reason string) {
			inst, image := supported()
			change(inst, &image)
			Expect(rootvolume.UnsupportedReason(inst, image)).To(Equal(reason))
		},
		Entry("a running instance and a matching image", func(*instance.Instance, *amifamily.AMI) {}, ""),
		Entry("a stopped instance", func(i *instance.Instance, _ *amifamily.AMI) { i.State = ec2types.InstanceStateNameStopped }, rootvolume.ReasonInstanceNotRunning),
		Entry("a bare metal instance", func(i *instance.Instance, _ *amifamily.AMI) { i.Type = "m5.metal" }, rootvolume.ReasonBareMetal),
		Entry("an instance with product codes", func(i *instance.Instance, _ *amifamily.AMI) { i.ProductCodes = []string{"abc"} }, rootvolume.ReasonInstanceProductCodes),
		Entry("a NitroTPM instance to a NitroTPM image", func(i *instance.Instance, a *amifamily.AMI) {
			i.TpmSupport = "v2.0"
			a.TpmSupport = ec2types.TpmSupportValuesV20
		}, ""),
		Entry("a NitroTPM instance to an image without NitroTPM", func(i *instance.Instance, _ *amifamily.AMI) { i.TpmSupport = "v2.0" }, rootvolume.ReasonInstanceNitroTPM),
		Entry("an instance without NitroTPM to a NitroTPM image", func(_ *instance.Instance, a *amifamily.AMI) { a.TpmSupport = ec2types.TpmSupportValuesV20 }, ""),
		Entry("an image that requires another boot mode", func(i *instance.Instance, a *amifamily.AMI) {
			i.BootMode = ec2types.InstanceBootModeValuesLegacyBios
			a.BootMode = ec2types.BootModeValuesUefi
		}, rootvolume.ReasonBootMode),
		Entry("an image with no boot mode", func(i *instance.Instance, _ *amifamily.AMI) { i.BootMode = ec2types.InstanceBootModeValuesLegacyBios }, ""),
		Entry("a uefi-preferred image", func(_ *instance.Instance, a *amifamily.AMI) { a.BootMode = ec2types.BootModeValuesUefiPreferred }, ""),
		Entry("a matching legacy-bios image", func(i *instance.Instance, a *amifamily.AMI) {
			i.BootMode = ec2types.InstanceBootModeValuesLegacyBios
			a.BootMode = ec2types.BootModeValuesLegacyBios
		}, ""),
		Entry("a matching uefi image", func(_ *instance.Instance, a *amifamily.AMI) { a.BootMode = ec2types.BootModeValuesUefi }, ""),
		Entry("an ENA instance to an image without ENA", func(_ *instance.Instance, a *amifamily.AMI) { a.EnaSupport = false }, rootvolume.ReasonENA),
		Entry("an instance without ENA to an ENA image", func(i *instance.Instance, _ *amifamily.AMI) { i.EnaSupport = false }, ""),
		Entry("an sriov-net instance to an image without it", func(i *instance.Instance, _ *amifamily.AMI) { i.SriovNetSupport = "simple" }, rootvolume.ReasonSriovNet),
		Entry("an sriov-net instance to an sriov-net image", func(i *instance.Instance, a *amifamily.AMI) {
			i.SriovNetSupport = "simple"
			a.SriovNetSupport = "simple"
		}, ""),
		Entry("differing billing information", func(_ *instance.Instance, a *amifamily.AMI) { a.UsageOperation = "RunInstances:0010" }, rootvolume.ReasonUsageOperation),
		Entry("billing information unknown on the instance", func(i *instance.Instance, a *amifamily.AMI) {
			i.UsageOperation = ""
			a.UsageOperation = "RunInstances:0010"
		}, ""),
		Entry("billing information unknown on the image", func(_ *instance.Instance, a *amifamily.AMI) { a.UsageOperation = "" }, ""),
		Entry("the instance's requirements first", func(i *instance.Instance, a *amifamily.AMI) {
			i.State = ec2types.InstanceStateNameStopping
			a.EnaSupport = false
		}, rootvolume.ReasonInstanceNotRunning),
	)
	DescribeTable("UnsupportedImageReason",
		func(change func(*amifamily.AMI), reason v1.InPlaceUpgradeReason) {
			_, image := supported()
			change(&image)
			Expect(rootvolume.UnsupportedImageReason(image)).To(Equal(reason))
		},
		Entry("a Linux image with a root snapshot", func(*amifamily.AMI) {}, v1.InPlaceUpgradeReason("")),
		Entry("an image with product codes", func(a *amifamily.AMI) { a.HasProductCodes = true }, v1.InPlaceUpgradeReasonProductCodes),
		Entry("an image without a root snapshot", func(a *amifamily.AMI) { a.RootSnapshotID = "" }, v1.InPlaceUpgradeReasonSnapshotNotReadable),
	)
})
