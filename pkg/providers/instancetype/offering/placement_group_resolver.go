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

package offering

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"weak"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/providers/placementgroup"
)

// PlacementGroupResolver expands each offering into N offerings (one per partition) for partition placement groups.
// This enables the scheduler to use TopologySpreadConstraints with the partition topology key.
// Expansions are memoized per source offering, so repeated calls return the same offerings and resolvers later in the
// chain can cache on them. An entry is dropped once its source offering is freed.
type PlacementGroupResolver struct {
	expanded sync.Map
}

type placementGroupKey struct {
	source     weak.Pointer[cloudprovider.Offering]
	partitions int
}

func (r *PlacementGroupResolver) ResolveOfferings(
	_ context.Context,
	_ *cloudprovider.InstanceType,
	offerings cloudprovider.Offerings,
	_ ec2types.InstanceTypeInfo,
	_ NodeClass,
	_ sets.Set[string],
	_ sets.Set[string],
	pg *placementgroup.PlacementGroup,
	_ *ResolveContext,
) cloudprovider.Offerings {
	if pg == nil || pg.Strategy != placementgroup.StrategyPartition {
		return offerings
	}
	partitionCount := int(pg.PartitionCount)
	if partitionCount <= 0 {
		return offerings
	}
	expanded := make([]*cloudprovider.Offering, 0, len(offerings)*partitionCount)
	for _, offering := range offerings {
		expanded = append(expanded, r.partitioned(offering, partitionCount)...)
	}
	return expanded
}

// partitioned returns the offering's partition copies. The returned slice is shared, so callers must not modify it.
// Reserved offerings are rebuilt on every call by the reserved capacity resolver, so they aren't memoized.
func (r *PlacementGroupResolver) partitioned(offering *cloudprovider.Offering, partitionCount int) []*cloudprovider.Offering {
	if offering.CapacityType() == karpv1.CapacityTypeReserved {
		return expandPartitions(offering, partitionCount)
	}
	key := placementGroupKey{source: weak.Make(offering), partitions: partitionCount}
	if cached, ok := r.expanded.Load(key); ok {
		return cached.([]*cloudprovider.Offering)
	}
	out := expandPartitions(offering, partitionCount)
	if actual, loaded := r.expanded.LoadOrStore(key, out); loaded {
		return actual.([]*cloudprovider.Offering)
	}
	runtime.AddCleanup(offering, func(key placementGroupKey) { r.expanded.Delete(key) }, key)
	return out
}

func expandPartitions(offering *cloudprovider.Offering, partitionCount int) []*cloudprovider.Offering {
	out := make([]*cloudprovider.Offering, 0, partitionCount)
	for partition := 1; partition <= partitionCount; partition++ {
		reqs := scheduling.NewRequirements(offering.Requirements.Values()...)
		reqs.Add(scheduling.NewRequirement(v1.LabelPlacementGroupPartition, corev1.NodeSelectorOpIn, fmt.Sprintf("%d", partition)))
		out = append(out, &cloudprovider.Offering{
			Requirements:        reqs,
			Price:               offering.Price,
			Available:           offering.Available,
			Compatible:          offering.Compatible,
			ReservationCapacity: offering.ReservationCapacity,
			CapacityOverride:    offering.CapacityOverride,
			OverheadOverride:    offering.OverheadOverride,
		})
	}
	return out
}
