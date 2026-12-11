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

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	arczonalshiftProvider "github.com/aws/karpenter-provider-aws/pkg/providers/arczonalshift"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	"github.com/aws/karpenter-provider-aws/pkg/providers/capacityreservation"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype/compatibility"
	"github.com/aws/karpenter-provider-aws/pkg/providers/placementgroup"

	"github.com/aws/karpenter-provider-aws/pkg/providers/pricing"
)

// ReservedCapacityResolver appends reserved capacity offerings for instance types
// that match capacity reservations defined on the NodeClass.
type ReservedCapacityResolver struct {
	PricingProvider             pricing.Provider
	CapacityReservationProvider capacityreservation.Provider
	UnavailableOfferings        *awscache.UnavailableOfferings
	ZonalshiftProvider          arczonalshiftProvider.Provider
}

func (r *ReservedCapacityResolver) ResolveOfferings(
	ctx context.Context,
	it *cloudprovider.InstanceType,
	offerings cloudprovider.Offerings,
	instanceTypeInfo ec2types.InstanceTypeInfo,
	nodeClass NodeClass,
	allZones sets.Set[string],
	shiftedZones sets.Set[string],
	pg *placementgroup.PlacementGroup,
	rc *ResolveContext,
) cloudprovider.Offerings {
	if !options.FromContext(ctx).FeatureGates.ReservedCapacity {
		return offerings
	}

	itZones := sets.New(it.Requirements.Get(corev1.LabelTopologyZone).Values()...)
	zoneInfo := rc.ZoneInfo
	isCompatibleWithNodeClass := compatibility.IsCompatibleWithNodeClass(instanceTypeInfo, nodeClass, pg)

	capacityReservations := nodeClass.CapacityReservations()
	for i := range capacityReservations {
		if capacityReservations[i].InstanceType != it.Name {
			continue
		}
		reservation := &capacityReservations[i]
		price := 0.0
		if odPrice, ok := r.PricingProvider.OnDemandPrice(ec2types.InstanceType(it.Name)); ok {
			// Divide the on-demand price by a sufficiently large constant. This allows us to treat the reservation as "free",
			// while maintaining relative ordering for consolidation. If the pricing details are unavailable for whatever reason,
			// still succeed to create the offering and leave the price at zero. This will break consolidation, but will allow
			// users to utilize the instances they're already paying for.
			price = odPrice / 10_000_000.0
		}
		isZonalShifted := false
		zonalInfo, zoneFound := lo.Find(zoneInfo, func(i v1.ZoneInfo) bool {
			return i.Zone == reservation.AvailabilityZone
		})
		if zoneFound {
			isZonalShifted = r.ZonalshiftProvider.IsZonalShifted(ctx, zonalInfo.ZoneID)
		}
		reservationCapacity := r.CapacityReservationProvider.GetAvailableInstanceCount(reservation.ID)
		offering := &cloudprovider.Offering{
			Requirements: scheduling.NewRequirements(
				scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeReserved),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, reservation.AvailabilityZone),
				scheduling.NewRequirement(cloudprovider.ReservationIDLabel, corev1.NodeSelectorOpIn, reservation.ID),
				scheduling.NewRequirement(v1.LabelCapacityReservationType, corev1.NodeSelectorOpIn, string(reservation.ReservationType)),
				scheduling.NewRequirement(v1.LabelCapacityReservationInterruptible, corev1.NodeSelectorOpIn, fmt.Sprintf("%t", reservation.Interruptible)),
			),
			Price: price,
			// Available is pure health (compat, zone, expiry, zonal shift, ICE) and is intentionally decoupled from
			// ReservationCapacity: a full-but-healthy reservation stays Available=true with ReservationCapacity=0, so
			// terminate-first disruption (RFC kubernetes-sigs/karpenter#3203) sees a no-headroom reservation instead of
			// stalling. Genuine unavailability (ICE'd, expiring, incompatible) still sets Available=false.
			Available: isCompatibleWithNodeClass && itZones.Has(reservation.AvailabilityZone) && reservation.State != v1.CapacityReservationStateExpiring && !isZonalShifted &&
				!r.UnavailableOfferings.IsUnavailable(ec2types.InstanceType(it.Name), reservation.AvailabilityZone, nil, karpv1.CapacityTypeReserved, awscache.WithReservationID(reservation.ID)),
			// Only NodeClass incompatibility is permanent; an expiring, zonally shifted, or ICE'd reservation is transient
			// and stays Compatible.
			Compatible:          isCompatibleWithNodeClass,
			ReservationCapacity: reservationCapacity,
		}
		if zoneFound {
			offering.Requirements.Add(scheduling.NewRequirement(v1.LabelTopologyZoneID, corev1.NodeSelectorOpIn, zonalInfo.ZoneID))
		}
		offering.UnavailableReason = r.unavailableReason(ec2types.InstanceType(it.Name), reservation, offering, itZones, isZonalShifted)
		offerings = append(offerings, offering)
	}
	return offerings
}

func (r *ReservedCapacityResolver) unavailableReason(instanceType ec2types.InstanceType, reservation *v1.CapacityReservation, offering *cloudprovider.Offering, itZones sets.Set[string], isZonalShifted bool) string {
	switch {
	case offering.Available || !offering.Compatible || !itZones.Has(reservation.AvailabilityZone):
		return ""
	case isZonalShifted:
		return ZonalShiftReason(reservation.AvailabilityZone)
	case reservation.State == v1.CapacityReservationStateExpiring:
		return ReservationExpiringReason(reservation.ID)
	}
	if code, ok := r.UnavailableOfferings.OfferingUnavailableReason(instanceType, reservation.AvailabilityZone, karpv1.CapacityTypeReserved, awscache.WithReservationID(reservation.ID)); ok {
		return ReservationUnavailableReason(reservation.ID, code)
	}
	return ""
}
