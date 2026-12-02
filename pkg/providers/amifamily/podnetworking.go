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
	"strconv"

	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

// PreAttach is the launch-request pod-address count for one instance type. Exactly one
// field is non-nil. It participates in the launch template hash, so two NodeClaims with
// different counts resolve to different launch templates and therefore to different
// CreateFleet batches.
type PreAttach struct {
	SecondaryIPCount *int32
	PrefixCount      *int32
}

// ResolvePreAttach derives the launch-request pod-address count for one instance type from
// the scheduling simulation's predicted pod count.
//
// Returns nil when proactive attachment is off, when the NodeClaim carries no pods request
// (a standalone NodeClaim, or one created before this field was populated), or when the
// corrected prediction is not positive. A nil result leaves the launch request payload
// exactly as it is today, so the reactive path is unchanged.
//
// The count is a floor, never a ceiling: maxPods stays on the instance type's own formula.
// Where the CNI is still permitted to allocate reactively, the pods an under-prediction
// missed take that path and the node ends up where it would have with no pre-attach at all.
// The VPC CNI with DISABLE_NETWORK_RESOURCE_PROVISIONING=true has no reactive path, so
// those pods get no address.
//
// prefixesUnavailable reports that no subnet this launch may land in can currently serve an
// IPv4 prefix. It selects the secondary-IP unit whatever unit was configured.
func ResolvePreAttach(nodeClass *v1.EC2NodeClass, nodeClaim *karpv1.NodeClaim, it *cloudprovider.InstanceType, prefixesUnavailable bool) *PreAttach {
	pn := nodeClass.Spec.PodNetworking
	if !pn.Enabled() {
		return nil
	}
	predicted, ok := nodeClaim.Spec.Resources.Requests[corev1.ResourcePods]
	if !ok {
		return nil
	}
	// The simulated value is a pod count, not an address count. hostNetwork pods occupy a
	// maxPods slot and consume no address, so they inflate it. DaemonSet pods are included,
	// added once by the core scheduler's FinalizeScheduling, as the minimum across
	// instance-type groups.
	ipPods := predicted.Value() - int64(lo.FromPtr(pn.HostNetworkPodAllowance))
	if ipPods <= 0 {
		return nil
	}

	// Cap at what the primary interface can actually hold. The VPC CNI uses only the
	// default network card, and the launch request can only pre-attach on interfaces the
	// launch template declares. Both units share the same per-interface ceiling of
	// Ipv4AddressesPerInterface - 1, one address being the interface's primary.
	//
	// Not read from Capacity[vpc.amazonaws.com/PrivateIPv4Address]: the provider sets that
	// only on Windows-compatible instance types (instancetype/types.go computeCapacity),
	// because it is the schedulable resource the Windows VPC resource controller advertises.
	limit := perInterfaceIPLimit(it) - 1
	if limit <= 0 {
		return nil
	}

	if pn.Unit == v1.PodNetworkingUnitPrefix && !prefixesUnavailable {
		prefixes := min(ceilDiv(ipPods, v1.AddressesPerIPv4Prefix), limit)
		//nolint:gosec // bounded above by the instance type's per-interface limit
		return &PreAttach{PrefixCount: lo.ToPtr(int32(prefixes))}
	}
	quantum := int64(lo.FromPtrOr(pn.Quantum, 1))
	if quantum < 1 {
		quantum = 1
	}
	addresses := min(ceilDiv(ipPods, quantum)*quantum, limit)
	//nolint:gosec // bounded above by the instance type's per-interface limit
	return &PreAttach{SecondaryIPCount: lo.ToPtr(int32(addresses))}
}

// perInterfaceIPLimit reads the instance type's EC2 Ipv4AddressesPerInterface value from
// the label the instance type provider publishes. Returns 0 when the label is absent, which
// disables proactive attachment for that instance type rather than risking an
// InvalidParameterValue at RunInstances.
func perInterfaceIPLimit(it *cloudprovider.InstanceType) int64 {
	req := it.Requirements.Get(v1.LabelInstanceIPv4AddressesPerInterface)
	if req == nil || len(req.Values()) != 1 {
		return 0
	}
	n, err := strconv.ParseInt(req.Values()[0], 10, 32)
	if err != nil {
		return 0
	}
	return n
}

func ceilDiv(n, d int64) int64 {
	return (n + d - 1) / d
}

// secondaryIPCount and prefixCount are nil-safe accessors so the caller can reduce a
// *PreAttach to the comparable scalars a launch-template grouping key needs.
func (p *PreAttach) secondaryIPCount() *int32 {
	if p == nil {
		return nil
	}
	return p.SecondaryIPCount
}

func (p *PreAttach) prefixCount() *int32 {
	if p == nil {
		return nil
	}
	return p.PrefixCount
}

// newPreAttach rebuilds a *PreAttach from the scalars carried through the grouping key.
func newPreAttach(secondaryIPs, prefixes int32) *PreAttach {
	switch {
	case prefixes > 0:
		return &PreAttach{PrefixCount: lo.ToPtr(prefixes)}
	case secondaryIPs > 0:
		return &PreAttach{SecondaryIPCount: lo.ToPtr(secondaryIPs)}
	default:
		return nil
	}
}
