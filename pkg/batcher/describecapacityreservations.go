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

package batcher

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/samber/lo"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
)

// maxCapacityReservationIDsPerCall bounds how many reservation IDs go into one DescribeCapacityReservations call.
const maxCapacityReservationIDsPerCall = 100

type DescribeCapacityReservationsBatcher struct {
	batcher *Batcher[ec2.DescribeCapacityReservationsInput, ec2.DescribeCapacityReservationsOutput]
}

func NewDescribeCapacityReservationsBatcher(ctx context.Context, ec2api sdk.EC2API) *DescribeCapacityReservationsBatcher {
	options := Options[ec2.DescribeCapacityReservationsInput, ec2.DescribeCapacityReservationsOutput]{
		Name:          "describe_capacity_reservations",
		IdleTimeout:   100 * time.Millisecond,
		MaxTimeout:    1 * time.Second,
		MaxItems:      maxCapacityReservationIDsPerCall,
		RequestHasher: capacityReservationFilterHasher,
		BatchExecutor: execDescribeCapacityReservationsBatch(ec2api),
	}
	return &DescribeCapacityReservationsBatcher{batcher: NewBatcher(ctx, options)}
}

// DescribeCapacityReservations describes a single reservation by ID. Concurrent calls with the same filters are sent
// to EC2 as one call.
func (b *DescribeCapacityReservationsBatcher) DescribeCapacityReservations(ctx context.Context, input *ec2.DescribeCapacityReservationsInput) (*ec2.DescribeCapacityReservationsOutput, error) {
	if len(input.CapacityReservationIds) != 1 {
		return nil, serrors.Wrap(fmt.Errorf("expected to receive a single capacity reservation only"), "capacity-reservation-count", len(input.CapacityReservationIds))
	}
	result := b.batcher.Add(ctx, input)
	return result.Output, result.Err
}

func capacityReservationFilterHasher(ctx context.Context, input *ec2.DescribeCapacityReservationsInput) uint64 {
	hash, err := hashstructure.Hash(input.Filters, hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	if err != nil {
		log.FromContext(ctx).Error(err, "failed hashing input filters")
	}
	return hash
}

func execDescribeCapacityReservationsBatch(ec2api sdk.EC2API) BatchExecutor[ec2.DescribeCapacityReservationsInput, ec2.DescribeCapacityReservationsOutput] {
	return func(ctx context.Context, inputs []*ec2.DescribeCapacityReservationsInput) []Result[ec2.DescribeCapacityReservationsOutput] {
		filters := inputs[0].Filters
		ids := lo.Uniq(lo.Map(inputs, func(in *ec2.DescribeCapacityReservationsInput, _ int) string { return in.CapacityReservationIds[0] }))
		byID := map[string]Result[ec2.DescribeCapacityReservationsOutput]{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		// MaxItems only triggers the batch, so more requests can arrive before it runs; EC2 takes up to 100 IDs per call.
		for _, chunk := range lo.Chunk(ids, maxCapacityReservationIDsPerCall) {
			wg.Go(func() {
				results := describeChunk(ctx, ec2api, chunk, filters)
				mu.Lock()
				defer mu.Unlock()
				for id, r := range results {
					byID[id] = r
				}
			})
		}
		wg.Wait()
		return lo.Map(inputs, func(in *ec2.DescribeCapacityReservationsInput, _ int) Result[ec2.DescribeCapacityReservationsOutput] {
			return byID[in.CapacityReservationIds[0]]
		})
	}
}

// describeChunk describes the IDs in one call. EC2 fails the whole call if any ID doesn't exist or is malformed, so on
// NotFound or Malformed it describes each ID on its own, and only the bad ID's caller gets the error. Other errors go to
// every caller.
func describeChunk(ctx context.Context, ec2api sdk.EC2API, ids []string, filters []ec2types.Filter) map[string]Result[ec2.DescribeCapacityReservationsOutput] {
	results := make(map[string]Result[ec2.DescribeCapacityReservationsOutput], len(ids))
	found, err := describeCapacityReservations(ctx, ec2api, &ec2.DescribeCapacityReservationsInput{CapacityReservationIds: ids, Filters: filters})
	if err == nil {
		byID := lo.GroupBy(found, func(r ec2types.CapacityReservation) string { return lo.FromPtr(r.CapacityReservationId) })
		for _, id := range ids {
			// A reservation the filters exclude, for example one that is no longer active, gets an empty result.
			results[id] = Result[ec2.DescribeCapacityReservationsOutput]{Output: &ec2.DescribeCapacityReservationsOutput{CapacityReservations: byID[id]}}
		}
		return results
	}
	if !isInvalidID(err) || len(ids) == 1 {
		for _, id := range ids {
			results[id] = Result[ec2.DescribeCapacityReservationsOutput]{Err: err}
		}
		return results
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			out, err := ec2api.DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{CapacityReservationIds: []string{id}, Filters: filters})
			mu.Lock()
			defer mu.Unlock()
			results[id] = Result[ec2.DescribeCapacityReservationsOutput]{Output: out, Err: err}
		})
	}
	wg.Wait()
	return results
}

// isInvalidID reports whether EC2 rejected the call because one of its IDs doesn't exist or is malformed.
func isInvalidID(err error) bool {
	if awserrors.IsNotFound(err) {
		return true
	}
	apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
	return ok && apiErr.ErrorCode() == awserrors.InvalidCapacityReservationIDMalformedCode
}

func describeCapacityReservations(ctx context.Context, ec2api sdk.EC2API, input *ec2.DescribeCapacityReservationsInput) ([]ec2types.CapacityReservation, error) {
	var reservations []ec2types.CapacityReservation
	paginator := ec2.NewDescribeCapacityReservationsPaginator(ec2api, input)
	for paginator.HasMorePages() {
		out, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		reservations = append(reservations, out.CapacityReservations...)
	}
	return reservations, nil
}
