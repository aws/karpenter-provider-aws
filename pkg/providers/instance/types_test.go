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

package instance

import (
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("capacityReservationStateFromInstance", func() {
	It("should record the raw reservation state", func() {
		i := ec2types.Instance{
			CapacityReservationId: lo.ToPtr("cr-2"),
			CapacityReservationSpecification: &ec2types.CapacityReservationSpecificationResponse{
				CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
				CapacityReservationTarget:     &ec2types.CapacityReservationTargetResponse{CapacityReservationId: lo.ToPtr("cr-1")},
			},
			PlatformDetails: lo.ToPtr("Linux/UNIX"),
		}
		Expect(capacityReservationStateFromInstance(i)).To(Equal(CapacityReservationState{
			Preference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly, TargetID: "cr-1", CoveringID: "cr-2", Platform: "Linux/UNIX",
		}))
	})
})
