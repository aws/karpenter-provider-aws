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

package amifamily

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	karpopts "github.com/aws/karpenter-provider-aws/pkg/operator/options"
)

const gibBytes = 1 << 30

// ComputeEphemeralStorageVolumeSizeGiB computes the size, in whole GiB, of a node's ephemeral/root
// EBS volume from the sum of its pending pods' ephemeral-storage requests plus the configured
// overhead. The result is floored at both the AMI family's default volume size (so a node never
// gets a smaller volume than the scheduler advertised as available ephemeral-storage capacity)
// and the configured minimum, and capped at the EBS volume size limit.
//
// Rounding is always up to whole GiB, matching launchtemplate.volumeSize. Float arithmetic keeps
// very large requests from overflowing int64 before the result is clamped.
func ComputeEphemeralStorageVolumeSizeGiB(requests corev1.ResourceList, overhead, minVolumeSize, defaultVolumeSize resource.Quantity) int64 {
	requested := requests[corev1.ResourceEphemeralStorage]
	desired := int64(math.Ceil((requested.AsApproximateFloat64() + overhead.AsApproximateFloat64()) / float64(gibBytes)))
	floor := max(quantityGiBCeil(defaultVolumeSize), quantityGiBCeil(minVolumeSize), 1)
	return min(max(desired, floor), karpopts.MaxEphemeralStorageVolumeSizeGiB)
}

func quantityGiBCeil(q resource.Quantity) int64 {
	return int64(math.Ceil(q.AsApproximateFloat64() / float64(gibBytes)))
}

// ResolveEphemeralStorageBlockDeviceMappings dynamically sizes the node's ephemeral/root EBS volume
// from the NodeClaim's ephemeral-storage requests, which core Karpenter populates with the sum of
// the pods being bin-packed onto that node (including daemon overhead).
//
// It never overrides an explicit volumeSize from the NodeClass, so static quantities and
// volumeSize CEL expressions always take precedence. When the NodeClass provides no
// blockDeviceMappings, the AMI family's default mappings are used as the starting point (preserving
// e.g. Bottlerocket's separate 6Gi root device). When the NodeClass does provide mappings, only an
// existing target device is sized; mappings that omit it are left untouched.
//
// Sizing is skipped for Custom AMI families (unknown ephemeral device) and when instanceStorePolicy
// is RAID0 (ephemeral storage comes from NVMe instance store rather than EBS). The input slice is
// never mutated; a copy is returned when a size is applied.
func ResolveEphemeralStorageBlockDeviceMappings(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	nodeClaim *karpv1.NodeClaim,
	amiFamily AMIFamily,
	blockDeviceMappings []*v1.BlockDeviceMapping,
) []*v1.BlockDeviceMapping {
	opts := karpopts.FromContext(ctx)
	if opts == nil || lo.FromPtr(nodeClass.Spec.InstanceStorePolicy) == v1.InstanceStorePolicyRAID0 {
		return blockDeviceMappings
	}
	overhead, err := resource.ParseQuantity(opts.EphemeralStorageOverhead)
	if err != nil || overhead.Sign() < 0 {
		return blockDeviceMappings
	}
	minVolumeSize, err := resource.ParseQuantity(opts.EphemeralStorageMinVolumeSize)
	if err != nil || minVolumeSize.Sign() <= 0 {
		return blockDeviceMappings
	}
	ephemeralDevice := amiFamily.EphemeralBlockDevice()
	if ephemeralDevice == nil && len(nodeClass.Spec.BlockDeviceMappings) == 0 {
		return blockDeviceMappings
	}
	idx := -1
	if len(nodeClass.Spec.BlockDeviceMappings) > 0 {
		// A rootVolume: true entry is Karpenter's explicit marker for the node's root volume.
		idx = slices.IndexFunc(blockDeviceMappings, func(bdm *v1.BlockDeviceMapping) bool {
			return bdm != nil && bdm.RootVolume
		})
	}
	if idx == -1 && ephemeralDevice != nil {
		idx = slices.IndexFunc(blockDeviceMappings, func(bdm *v1.BlockDeviceMapping) bool {
			return bdm != nil && bdm.EBS != nil && aws.ToString(bdm.DeviceName) == aws.ToString(ephemeralDevice)
		})
	}
	if idx == -1 {
		return blockDeviceMappings
	}
	target := blockDeviceMappings[idx]
	if target == nil || target.EBS == nil || (len(nodeClass.Spec.BlockDeviceMappings) > 0 && target.EBS.VolumeSize != nil) {
		return blockDeviceMappings
	}
	// When NodeClass has no blockDeviceMappings, target comes from the AMI family defaults and
	// its volumeSize is the default floor (e.g. 50Gi on Windows, 20Gi on AL2023/Bottlerocket).
	// Using it as the floor guarantees dynamic sizing never shrinks the AMI family's default.
	defaultVolumeSize := resource.MustParse(aws.ToString(DefaultEBS.VolumeSize))
	if target.EBS.VolumeSize != nil {
		if q, err := resource.ParseQuantity(*target.EBS.VolumeSize); err == nil {
			defaultVolumeSize = q
		}
	}
	sizeGiB := ComputeEphemeralStorageVolumeSizeGiB(nodeClaim.Spec.Resources.Requests, overhead, minVolumeSize, defaultVolumeSize)
	// Respect the max supported size of an explicitly requested EBS volume type, and never shrink
	// below the AMI family's default even if that type's minimum is larger.
	if limits, ok := volumeSizeLimitsGiB[lo.FromPtr(target.EBS.VolumeType)]; ok {
		sizeGiB = min(sizeGiB, limits.max)
	}
	if sizeGiB < quantityGiBCeil(defaultVolumeSize) {
		sizeGiB = quantityGiBCeil(defaultVolumeSize)
	}
	resolved := slices.Clone(blockDeviceMappings)
	updated := target.DeepCopy()
	updated.EBS.VolumeSize = lo.ToPtr(fmt.Sprintf("%dGi", sizeGiB))
	resolved[idx] = updated
	return resolved
}
