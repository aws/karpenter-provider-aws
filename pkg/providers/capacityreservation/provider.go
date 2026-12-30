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

package capacityreservation

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/utils/clock"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	"github.com/aws/karpenter-provider-aws/pkg/batcher"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
)

type Provider interface {
	List(context.Context, ...v1.CapacityReservationSelectorTerm) ([]*ec2types.CapacityReservation, error)
	GetAvailableInstanceCount(string) int
	SetAvailableInstanceCount(string, int)
	MarkLaunched(string)
	// MarkTerminated returns instanceID's slot to the reservation. Repeat calls for the same instance are no-ops.
	MarkTerminated(reservationID, instanceID string)
	// DescribeAvailableInstanceCount reads id's available count from EC2, skipping the cache. A reservation that isn't
	// active has none.
	DescribeAvailableInstanceCount(ctx context.Context, id string) (int, error)
}

type DefaultProvider struct {
	availabilityCache
	// mu dedupes concurrent cache misses for tag queries. ID queries are deduped by the batcher instead.
	mu sync.Mutex

	ec2api           sdk.EC2API
	batcher          *batcher.DescribeCapacityReservationsBatcher
	clk              clock.Clock
	reservationCache *cache.Cache
	cm               *pretty.ChangeMonitor
}

func NewProvider(
	ctx context.Context,
	ec2api sdk.EC2API,
	clk clock.Clock,
	reservationCache, reservationAvailabilityCache *cache.Cache,
) *DefaultProvider {
	return &DefaultProvider{
		availabilityCache: availabilityCache{
			availabilityCache: reservationAvailabilityCache,
			terminationCache:  cache.New(terminatedInstanceTTL, time.Minute),
			clk:               clk,
		},
		ec2api:           ec2api,
		batcher:          batcher.NewDescribeCapacityReservationsBatcher(ctx, ec2api),
		clk:              clk,
		reservationCache: reservationCache,
		cm:               pretty.NewChangeMonitor(),
	}
}

func (p *DefaultProvider) List(ctx context.Context, selectorTerms ...v1.CapacityReservationSelectorTerm) ([]*ec2types.CapacityReservation, error) {
	// Callers such as the expiration controller pass one ID term per NodeClaim, so the same reservation can repeat.
	queries := lo.UniqBy(QueriesFromSelectorTerms(selectorTerms...), func(q *Query) string { return q.CacheKey() })
	reservations, queries := p.resolveCachedQueries(queries...)
	idQueries, tagQueries := lo.FilterReject(queries, func(q *Query, _ int) bool { return q.ID != "" })

	found, err := p.describeByID(ctx, idQueries)
	if err != nil {
		return nil, err
	}
	reservations = append(reservations, found...)
	found, err = p.describeByTags(ctx, tagQueries)
	if err != nil {
		return nil, err
	}
	reservations = append(reservations, found...)
	return p.filterReservations(reservations), nil
}

// describeByID sends every ID query to the batcher at once, so concurrent lookups, from this call or any other, share
// one DescribeCapacityReservations call per batch.
func (p *DefaultProvider) describeByID(ctx context.Context, queries []*Query) ([]*ec2types.CapacityReservation, error) {
	results := make([][]*ec2types.CapacityReservation, len(queries))
	errs := make([]error, len(queries))
	var wg sync.WaitGroup
	for i, q := range queries {
		wg.Go(func() {
			out, err := p.batcher.DescribeCapacityReservations(ctx, q.DescribeCapacityReservationsInput())
			if err != nil {
				// A missing ID is cached as empty, as a NotFound single-ID query always was.
				if !awserrors.IsNotFound(err) {
					errs[i] = fmt.Errorf("listing capacity reservations, %w", err)
					return
				}
				out = &ec2.DescribeCapacityReservationsOutput{}
			}
			results[i] = lo.ToSlicePtr(out.CapacityReservations)
			p.syncAvailability(availability(results[i]))
			p.reservationCache.SetDefault(q.CacheKey(), results[i])
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return lo.Flatten(results), nil
}

// describeByTags runs the tag queries under the lock, so concurrent callers that miss the same cache entry make one call.
func (p *DefaultProvider) describeByTags(ctx context.Context, queries []*Query) ([]*ec2types.CapacityReservation, error) {
	if len(queries) == 0 {
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Another caller may have filled these while we waited for the lock.
	reservations, queries := p.resolveCachedQueries(queries...)
	for _, q := range queries {
		var queryReservations []*ec2types.CapacityReservation
		paginator := ec2.NewDescribeCapacityReservationsPaginator(p.ec2api, q.DescribeCapacityReservationsInput())
		for paginator.HasMorePages() {
			out, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("listing capacity reservations, %w", err)
			}
			queryReservations = append(queryReservations, lo.ToSlicePtr(out.CapacityReservations)...)
		}
		p.syncAvailability(availability(queryReservations))
		p.reservationCache.SetDefault(q.CacheKey(), queryReservations)
		reservations = append(reservations, queryReservations...)
	}
	return reservations, nil
}

func (p *DefaultProvider) DescribeAvailableInstanceCount(ctx context.Context, id string) (int, error) {
	out, err := p.batcher.DescribeCapacityReservations(ctx, (&Query{ID: id}).DescribeCapacityReservationsInput())
	if awserrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("describing capacity reservation, %w", err)
	}
	r, ok := lo.First(out.CapacityReservations)
	if !ok {
		return 0, nil
	}
	return int(lo.FromPtr(r.AvailableInstanceCount)), nil
}

func availability(reservations []*ec2types.CapacityReservation) map[string]int {
	return lo.SliceToMap(reservations, func(r *ec2types.CapacityReservation) (string, int) {
		return *r.CapacityReservationId, int(*r.AvailableInstanceCount)
	})
}

func (p *DefaultProvider) resolveCachedQueries(queries ...*Query) (reservations []*ec2types.CapacityReservation, remainingQueries []*Query) {
	for _, q := range queries {
		if value, ok := p.reservationCache.Get(q.CacheKey()); ok {
			reservations = append(reservations, value.([]*ec2types.CapacityReservation)...)
		} else {
			remainingQueries = append(remainingQueries, q)
		}
	}
	return reservations, remainingQueries
}

// filterReservations removes duplicate and expired reservations
func (p *DefaultProvider) filterReservations(reservations []*ec2types.CapacityReservation) []*ec2types.CapacityReservation {
	return lo.Filter(lo.UniqBy(reservations, func(r *ec2types.CapacityReservation) string {
		return *r.CapacityReservationId
	}), func(r *ec2types.CapacityReservation, _ int) bool {
		if r.EndDate == nil {
			return true
		}
		return r.EndDate.After(p.clk.Now())
	})
}
