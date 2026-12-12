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

package batcher_test

import (
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"

	"github.com/aws/karpenter-provider-aws/pkg/batcher"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("DescribeCapacityReservations Batcher", func() {
	var b *batcher.DescribeCapacityReservationsBatcher
	activeFilter := []ec2types.Filter{{Name: aws.String("state"), Values: []string{string(ec2types.CapacityReservationStateActive)}}}

	describeConcurrently := func(ids []string) map[string]*ec2.DescribeCapacityReservationsOutput {
		var mu sync.Mutex
		var wg sync.WaitGroup
		outputs := map[string]*ec2.DescribeCapacityReservationsOutput{}
		for _, id := range ids {
			wg.Go(func() {
				defer GinkgoRecover()
				out, err := b.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{
					CapacityReservationIds: []string{id},
					Filters:                activeFilter,
				})
				Expect(err).ToNot(HaveOccurred())
				mu.Lock()
				defer mu.Unlock()
				outputs[id] = out
			})
		}
		wg.Wait()
		return outputs
	}

	BeforeEach(func() {
		fakeEC2API.Reset()
		b = batcher.NewDescribeCapacityReservationsBatcher(ctx, fakeEC2API)
	})

	It("should describe concurrent lookups in one call and give each caller only its reservation", func() {
		ids := lo.Times(20, func(i int) string { return fmt.Sprintf("cr-%02d", i) })
		fakeEC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{
			CapacityReservations: lo.Map(ids, func(id string, _ int) ec2types.CapacityReservation {
				return ec2types.CapacityReservation{CapacityReservationId: aws.String(id), State: ec2types.CapacityReservationStateActive, AvailableInstanceCount: aws.Int32(1), OwnerId: aws.String("012345678901"), InstanceMatchCriteria: ec2types.InstanceMatchCriteriaTargeted}
			}),
		})
		outputs := describeConcurrently(ids)
		Expect(fakeEC2API.DescribeCapacityReservationsInputs.Len()).To(Equal(1))
		Expect(fakeEC2API.DescribeCapacityReservationsInputs.Pop().CapacityReservationIds).To(ConsistOf(ids))
		for _, id := range ids {
			Expect(outputs[id].CapacityReservations).To(HaveLen(1))
			Expect(*outputs[id].CapacityReservations[0].CapacityReservationId).To(Equal(id))
		}
	})
	It("should send a repeated ID once", func() {
		fakeEC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{
			CapacityReservations: []ec2types.CapacityReservation{{CapacityReservationId: aws.String("cr-1"), State: ec2types.CapacityReservationStateActive, AvailableInstanceCount: aws.Int32(1), OwnerId: aws.String("012345678901"), InstanceMatchCriteria: ec2types.InstanceMatchCriteriaTargeted}},
		})
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				defer GinkgoRecover()
				out, err := b.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{CapacityReservationIds: []string{"cr-1"}, Filters: activeFilter})
				Expect(err).ToNot(HaveOccurred())
				Expect(out.CapacityReservations).To(HaveLen(1))
			})
		}
		wg.Wait()
		Expect(fakeEC2API.DescribeCapacityReservationsInputs.Len()).To(Equal(1))
		Expect(fakeEC2API.DescribeCapacityReservationsInputs.Pop().CapacityReservationIds).To(Equal([]string{"cr-1"}))
	})
	It("should fall back to one call per ID when one ID is not found, without failing the others", func() {
		fakeEC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{
			CapacityReservations: []ec2types.CapacityReservation{
				{CapacityReservationId: aws.String("cr-1"), State: ec2types.CapacityReservationStateActive, AvailableInstanceCount: aws.Int32(1), OwnerId: aws.String("012345678901"), InstanceMatchCriteria: ec2types.InstanceMatchCriteriaTargeted},
				{CapacityReservationId: aws.String("cr-2"), State: ec2types.CapacityReservationStateActive, AvailableInstanceCount: aws.Int32(1), OwnerId: aws.String("012345678901"), InstanceMatchCriteria: ec2types.InstanceMatchCriteriaTargeted},
			},
		})
		// The batched call fails as EC2 does for an unknown ID; the per-ID calls then succeed.
		fakeEC2API.NextError.Set(&smithy.GenericAPIError{Code: "InvalidCapacityReservationId.NotFound", Message: "cr-gone not found"})
		outputs := describeConcurrently([]string{"cr-1", "cr-2", "cr-gone"})
		Expect(fakeEC2API.DescribeCapacityReservationsInputs.Len()).To(Equal(4))
		Expect(outputs["cr-1"].CapacityReservations).To(HaveLen(1))
		Expect(outputs["cr-2"].CapacityReservations).To(HaveLen(1))
		Expect(outputs["cr-gone"].CapacityReservations).To(BeEmpty())
	})
	It("should reject a lookup of more than one ID", func() {
		_, err := b.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{CapacityReservationIds: []string{"cr-1", "cr-2"}})
		Expect(err).To(HaveOccurred())
	})
})
