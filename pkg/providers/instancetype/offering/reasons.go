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

import "fmt"

func ZonalShiftReason(zone string) string {
	return fmt.Sprintf("zone %s: zonal shift in progress", zone)
}

func SubnetsExhaustedReason(zone string) string {
	return fmt.Sprintf("zone %s: all subnets are out of free IP addresses", zone)
}

func CapacityTypeUnavailableReason(capacityType string) string {
	return fmt.Sprintf("%s: capacity type unavailable after a recent launch failure", capacityType)
}

func InsufficientCapacityReason(zone, capacityType, code string) string {
	return fmt.Sprintf("zone %s: recent %s launch failure%s", zone, capacityType, withCode(code))
}

func PlacementGroupInsufficientCapacityReason(zone, capacityType, placementGroupID, code string) string {
	return fmt.Sprintf("zone %s: recent %s launch failure in placement group %s%s", zone, capacityType, placementGroupID, withCode(code))
}

func NoPriceReason(zone, capacityType string) string {
	return fmt.Sprintf("zone %s: no %s price", zone, capacityType)
}

func ReservationExpiringReason(reservationID string) string {
	return fmt.Sprintf("capacity reservation %s: expiring", reservationID)
}

func ReservationUnavailableReason(reservationID, code string) string {
	return fmt.Sprintf("capacity reservation %s: recently unavailable%s", reservationID, withCode(code))
}

func withCode(code string) string {
	if code == "" {
		return ""
	}
	return fmt.Sprintf(" (%s)", code)
}
