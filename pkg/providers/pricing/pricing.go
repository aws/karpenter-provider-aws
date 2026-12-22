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

package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	pricingtypes "github.com/aws/aws-sdk-go-v2/service/pricing/types"
	"github.com/samber/lo"
	"go.uber.org/multierr"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"
)

var initialOnDemandPrices = lo.Assign(InitialOnDemandPricesAWS, InitialOnDemandPricesUSGov, InitialOnDemandPricesCN)

type Provider interface {
	LivenessProbe(*http.Request) error
	InstanceTypes() []ec2types.InstanceType
	OnDemandPrice(ec2types.InstanceType) (float64, bool)
	SpotPrice(ec2types.InstanceType, string) (float64, bool)
	// SupportsWindows reports whether the given instance type supports Windows,
	// as determined by the presence of Windows pricing in the EC2 Pricing API.
	// Before the first successful pricing update, this returns true (permissive default).
	SupportsWindows(ec2types.InstanceType) bool
	UpdateOnDemandPricing(context.Context) error
	UpdateSpotPricing(context.Context) error
}

// DefaultProvider provides actual pricing data to the AWS cloud provider to allow it to make more informed decisions
// regarding which instances to launch.  This is initialized at startup with a periodically updated static price list to
// support running in locations where pricing data is unavailable.  In those cases the static pricing data provides a
// relative ordering that is still more accurate than our previous pricing model.  In the event that a pricing update
// fails, the previous pricing information is retained and used which may be the static initial pricing data if pricing
// updates never succeed.
type ProviderOption func(*DefaultProvider)

// WithSkipRegionCheck disables the region-based skip for GovCloud check.
// This is used by the codegen script which calls the Pricing API from us-east-1 to fetch
// pricing for all regions including GovCloud.
func WithSkipRegionCheck() ProviderOption {
	return func(p *DefaultProvider) { p.skipRegionCheck = true }
}

type DefaultProvider struct {
	ec2             sdk.EC2API
	pricing         sdk.PricingAPI
	region          string
	isolatedVPC     bool
	skipRegionCheck bool
	cm              *pretty.ChangeMonitor

	muOnDemand     sync.RWMutex
	onDemandPrices map[ec2types.InstanceType]float64

	muSpot             sync.RWMutex
	spotPrices         map[ec2types.InstanceType]zonal
	spotPricingUpdated bool

	muWindows              sync.RWMutex
	windowsInstanceTypes   map[ec2types.InstanceType]struct{}
	windowsPricingResolved bool
}

// zonalPricing is used to capture the per-zone price
// for spot data as well as the default price
// based on on-demand price when the provisioningController first
// comes up
type zonal struct {
	defaultPrice float64 // Used until we get the spot pricing data
	prices       map[string]float64
}

func combineZonalPricing(pricingData ...zonal) zonal {
	z := newZonalPricing(0)
	for _, elem := range pricingData {
		if elem.defaultPrice != 0 {
			z.defaultPrice = elem.defaultPrice
		}
		for zone, price := range elem.prices {
			z.prices[zone] = price
		}
	}
	return z
}

func newZonalPricing(defaultPrice float64) zonal {
	z := zonal{
		prices: map[string]float64{},
	}
	z.defaultPrice = defaultPrice
	return z
}

// NewAPI returns a pricing API configured based on the cluster region.
func NewAPI(cfg aws.Config) *pricing.Client {
	return NewAPIWithEndpointRegion(cfg, "")
}

// NewAPIWithEndpointRegion returns a pricing API configured for an endpoint region.
// When endpointRegion is empty, the endpoint region is selected from cfg.Region.
func NewAPIWithEndpointRegion(cfg aws.Config, endpointRegion string) *pricing.Client {
	pricingAPIRegion := endpointRegion
	if pricingAPIRegion == "" {
		// pricing API doesn't have an endpoint in all regions
		pricingAPIRegion = "us-east-1"
		if strings.HasPrefix(cfg.Region, "ap-") {
			pricingAPIRegion = "ap-south-1"
		} else if strings.HasPrefix(cfg.Region, "cn-") {
			pricingAPIRegion = "cn-northwest-1"
		} else if strings.HasPrefix(cfg.Region, "eu-") {
			pricingAPIRegion = "eu-central-1"
		}
	}
	pricingCfg := cfg.Copy()
	pricingCfg.Region = pricingAPIRegion
	return pricing.NewFromConfig(pricingCfg)
}

func NewDefaultProvider(pricing sdk.PricingAPI, ec2Api sdk.EC2API, region string, isolatedVPC bool, opts ...ProviderOption) *DefaultProvider {
	p := &DefaultProvider{
		region:      region,
		ec2:         ec2Api,
		pricing:     pricing,
		cm:          pretty.NewChangeMonitor(),
		isolatedVPC: isolatedVPC,
	}
	for _, opt := range opts {
		opt(p)
	}
	// sets the pricing data from the static default state for the provider
	p.Reset()

	return p
}

// InstanceTypes returns the list of all instance types for which either a spot or on-demand price is known.
func (p *DefaultProvider) InstanceTypes() []ec2types.InstanceType {
	p.muOnDemand.RLock()
	p.muSpot.RLock()
	defer p.muOnDemand.RUnlock()
	defer p.muSpot.RUnlock()
	return lo.Union(lo.Keys(p.onDemandPrices), lo.Keys(p.spotPrices))
}

// OnDemandPrice returns the last known on-demand price for a given instance type, returning an error if there is no
// known on-demand pricing for the instance type.
func (p *DefaultProvider) OnDemandPrice(instanceType ec2types.InstanceType) (float64, bool) {
	p.muOnDemand.RLock()
	defer p.muOnDemand.RUnlock()
	price, ok := p.onDemandPrices[instanceType]
	if !ok {
		return 0.0, false
	}
	return price, true
}

// SupportsWindows reports whether the given instance type supports Windows,
// as determined by the presence of Windows pricing in the EC2 Pricing API.
// Before the first successful pricing update, this returns true (permissive default)
// so that no instance types are incorrectly filtered before runtime data is available.
func (p *DefaultProvider) SupportsWindows(instanceType ec2types.InstanceType) bool {
	p.muWindows.RLock()
	defer p.muWindows.RUnlock()
	if !p.windowsPricingResolved {
		return true
	}
	_, ok := p.windowsInstanceTypes[instanceType]
	return ok
}

// SpotPrice returns the last known spot price for a given instance type and zone, returning an error
// if there is no known spot pricing for that instance type or zone
func (p *DefaultProvider) SpotPrice(instanceType ec2types.InstanceType, zone string) (float64, bool) {
	p.muSpot.RLock()
	defer p.muSpot.RUnlock()
	if val, ok := p.spotPrices[instanceType]; ok {
		if !p.spotPricingUpdated {
			return val.defaultPrice, true
		}
		if price, ok := p.spotPrices[instanceType].prices[zone]; ok {
			return price, true
		}
		return 0.0, false
	}
	return 0.0, false
}

func (p *DefaultProvider) UpdateOnDemandPricing(ctx context.Context) error {
	// standard on-demand instances
	var wg sync.WaitGroup
	var onDemandPrices, onDemandMetalPrices map[ec2types.InstanceType]float64
	var windowsTypes map[ec2types.InstanceType]struct{}
	var onDemandErr, onDemandMetalErr, windowsErr error

	// if we are in isolated vpc, skip updating on demand pricing
	// as pricing api may not be available
	if p.isolatedVPC {
		if p.cm.HasChanged("on-demand-prices", nil) {
			log.FromContext(ctx).V(1).Info("running in an isolated VPC, on-demand pricing information will not be updated")
		}
		return nil
	}

	if !p.skipRegionCheck && strings.HasPrefix(p.region, "us-gov") {
		if p.cm.HasChanged("on-demand-prices", nil) {
			log.FromContext(ctx).V(1).Info("pricing APIs aren't available in AWS GovCloud regions, on-demand pricing information will not be updated")
		}
		return nil
	}

	p.muOnDemand.Lock()
	defer p.muOnDemand.Unlock()

	wg.Go(func() {
		onDemandPrices, onDemandErr = p.fetchOnDemandPricing(ctx,
			pricingtypes.Filter{
				Field: aws.String("tenancy"),
				Type:  "TERM_MATCH",
				Value: aws.String("Shared"),
			},
			pricingtypes.Filter{
				Field: aws.String("productFamily"),
				Type:  "TERM_MATCH",
				Value: aws.String("Compute Instance"),
			})
	})

	// bare metal on-demand prices
	wg.Go(func() {
		onDemandMetalPrices, onDemandMetalErr = p.fetchOnDemandPricing(ctx,
			pricingtypes.Filter{
				Field: aws.String("tenancy"),
				Type:  "TERM_MATCH",
				Value: aws.String("Dedicated"),
			},
			pricingtypes.Filter{
				Field: aws.String("productFamily"),
				Type:  "TERM_MATCH",
				Value: aws.String("Compute Instance (bare metal)"),
			})
	})

	// Discover which instance types support Windows by querying for Windows pricing.
	// Instance types that appear in the Windows pricing results are Windows-compatible.
	wg.Go(func() {
		windowsTypes, windowsErr = p.fetchWindowsInstanceTypes(ctx)
	})

	wg.Wait()

	err := multierr.Append(onDemandErr, onDemandMetalErr)
	if err != nil {
		return fmt.Errorf("retreiving on-demand pricing data, %w", err)
	}

	if len(onDemandPrices) == 0 || len(onDemandMetalPrices) == 0 {
		return fmt.Errorf("no on-demand pricing found")
	}

	// Maintain previously retrieved pricing data
	p.onDemandPrices = lo.Assign(p.onDemandPrices, onDemandPrices, onDemandMetalPrices)
	if p.cm.HasChanged("on-demand-prices", p.onDemandPrices) {
		log.FromContext(ctx).WithValues("instance-type-count", len(p.onDemandPrices)).V(1).Info("updated on-demand pricing")
	}

	// Update Windows-supported instance types. A failure here is non-fatal — the permissive
	// default (all types considered compatible) remains until the next successful update.
	if windowsErr != nil {
		log.FromContext(ctx).V(1).Info("unable to determine Windows-compatible instance types from pricing data", "error", windowsErr)
	} else if len(windowsTypes) > 0 {
		p.muWindows.Lock()
		p.windowsInstanceTypes = windowsTypes
		p.windowsPricingResolved = true
		p.muWindows.Unlock()
		if p.cm.HasChanged("windows-instance-types", windowsTypes) {
			log.FromContext(ctx).WithValues("instance-type-count", len(windowsTypes)).V(1).Info("updated Windows-compatible instance types")
		}
	}
	return nil
}

func (p *DefaultProvider) fetchOnDemandPricing(ctx context.Context, additionalFilters ...pricingtypes.Filter) (map[ec2types.InstanceType]float64, error) {
	prices := map[ec2types.InstanceType]float64{}
	filters := append([]pricingtypes.Filter{
		{
			Field: aws.String("regionCode"),
			Type:  "TERM_MATCH",
			Value: aws.String(p.region),
		},
		{
			Field: aws.String("serviceCode"),
			Type:  "TERM_MATCH",
			Value: aws.String("AmazonEC2"),
		},
		{
			Field: aws.String("preInstalledSw"),
			Type:  "TERM_MATCH",
			Value: aws.String("NA"),
		},
		{
			Field: aws.String("operatingSystem"),
			Type:  "TERM_MATCH",
			Value: aws.String("Linux"),
		},
		{
			Field: aws.String("capacitystatus"),
			Type:  "TERM_MATCH",
			Value: aws.String("Used"),
		},
		{
			Field: aws.String("marketoption"),
			Type:  "TERM_MATCH",
			Value: aws.String("OnDemand"),
		}},
		additionalFilters...)

	input := &pricing.GetProductsInput{
		Filters:     filters,
		ServiceCode: aws.String("AmazonEC2"),
		// MaxResults for DescribeInstances is capped at 100
		MaxResults: lo.ToPtr[int32](100),
	}

	paginator := pricing.NewGetProductsPaginator(p.pricing, input)
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(ctx)

		if err != nil {
			return nil, fmt.Errorf("getting pricing data, %w", err)
		}
		prices = lo.Assign(prices, p.onDemandPage(ctx, output))
	}

	return prices, nil
}

// fetchWindowsInstanceTypes queries the EC2 Pricing API for Windows on-demand pricing
// and returns the set of instance types that have Windows pricing entries. This is used
// to determine Windows compatibility at runtime rather than relying on a hardcoded list.
func (p *DefaultProvider) fetchWindowsInstanceTypes(ctx context.Context) (map[ec2types.InstanceType]struct{}, error) {
	result := map[ec2types.InstanceType]struct{}{}
	filters := []pricingtypes.Filter{
		{
			Field: aws.String("regionCode"),
			Type:  "TERM_MATCH",
			Value: aws.String(p.region),
		},
		{
			Field: aws.String("serviceCode"),
			Type:  "TERM_MATCH",
			Value: aws.String("AmazonEC2"),
		},
		{
			Field: aws.String("preInstalledSw"),
			Type:  "TERM_MATCH",
			Value: aws.String("NA"),
		},
		{
			Field: aws.String("operatingSystem"),
			Type:  "TERM_MATCH",
			Value: aws.String("Windows"),
		},
		{
			Field: aws.String("capacitystatus"),
			Type:  "TERM_MATCH",
			Value: aws.String("Used"),
		},
		{
			Field: aws.String("marketoption"),
			Type:  "TERM_MATCH",
			Value: aws.String("OnDemand"),
		},
		{
			Field: aws.String("tenancy"),
			Type:  "TERM_MATCH",
			Value: aws.String("Shared"),
		},
		{
			Field: aws.String("productFamily"),
			Type:  "TERM_MATCH",
			Value: aws.String("Compute Instance"),
		},
	}
	input := &pricing.GetProductsInput{
		Filters:     filters,
		ServiceCode: aws.String("AmazonEC2"),
		MaxResults:  lo.ToPtr[int32](100),
	}
	paginator := pricing.NewGetProductsPaginator(p.pricing, input)
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("getting Windows pricing data, %w", err)
		}
		for it := range p.onDemandPage(ctx, output) {
			result[it] = struct{}{}
		}
	}
	return result, nil
}

func (p *DefaultProvider) spotPage(ctx context.Context, output *ec2.DescribeSpotPriceHistoryOutput) map[ec2types.InstanceType]zonal {
	result := map[ec2types.InstanceType]zonal{}
	for _, sph := range output.SpotPriceHistory {
		spotPriceStr := aws.ToString(sph.SpotPrice)
		spotPrice, err := strconv.ParseFloat(spotPriceStr, 64)
		// these errors shouldn't occur, but if pricing API does have an error, we ignore the record
		if err != nil {
			log.FromContext(ctx).V(1).Info(fmt.Sprintf("unable to parse price record %#v", sph))
			continue
		}
		if sph.Timestamp == nil {
			continue
		}
		instanceType := sph.InstanceType
		az := aws.ToString(sph.AvailabilityZone)
		_, ok := result[instanceType]
		if !ok {
			result[instanceType] = zonal{
				prices: map[string]float64{},
			}
		}
		result[instanceType].prices[az] = spotPrice

	}
	return result
}

// turning off cyclo here, it measures as a 12 due to all of the type checks of the pricing data which returns a deeply
// nested map[string]any
// nolint: gocyclo
func (p *DefaultProvider) onDemandPage(ctx context.Context, output *pricing.GetProductsOutput) map[ec2types.InstanceType]float64 {
	// this isn't the full pricing struct, just the portions we care about
	type priceItem struct {
		Product struct {
			Attributes struct {
				InstanceType string
			}
		}
		Terms struct {
			OnDemand map[string]struct {
				PriceDimensions map[string]struct {
					PricePerUnit map[string]string
				}
			}
		}
	}

	result := map[ec2types.InstanceType]float64{}
	currency := "USD"
	if strings.HasPrefix(p.region, "cn-") {
		currency = "CNY"
	}
	for _, outer := range output.PriceList {
		pItem := &priceItem{}
		if err := json.Unmarshal([]byte(outer), pItem); err != nil {
			log.FromContext(ctx).Error(err, "failed unmarshaling pricing data")
		}
		if pItem.Product.Attributes.InstanceType == "" {
			continue
		}
		for _, term := range pItem.Terms.OnDemand {
			for _, v := range term.PriceDimensions {
				price, err := strconv.ParseFloat(v.PricePerUnit[currency], 64)
				if err != nil || price == 0 {
					continue
				}
				result[ec2types.InstanceType(pItem.Product.Attributes.InstanceType)] = price
			}
		}
	}

	return result
}

// nolint: gocyclo
func (p *DefaultProvider) UpdateSpotPricing(ctx context.Context) error {
	prices := map[ec2types.InstanceType]zonal{}

	p.muSpot.Lock()
	defer p.muSpot.Unlock()

	input := &ec2.DescribeSpotPriceHistoryInput{
		ProductDescriptions: []string{
			"Linux/UNIX",
			"Linux/UNIX (Amazon VPC)",
		},
		// get the latest spot price for each instance type
		StartTime: aws.Time(time.Now()),
		// MaxResults for DescribeSpotPriceHistory is set at 2000 arbitrarily since EC2 doesn't seem to limit page size here
		MaxResults: lo.ToPtr[int32](2000),
	}

	paginator := ec2.NewDescribeSpotPriceHistoryPaginator(p.ec2, input)
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("retrieving spot pricing data, %w", err)
		}
		for it, z := range p.spotPage(ctx, output) {
			prices[it] = combineZonalPricing(prices[it], z)
		}
	}
	if len(prices) == 0 {
		return fmt.Errorf("no spot pricing found")
	}
	totalOfferings := 0
	for it, zoneData := range prices {
		// Maintain previously retrieved pricing data
		p.spotPrices[it] = combineZonalPricing(p.spotPrices[it], zoneData)
		totalOfferings += len(zoneData.prices)
	}

	p.spotPricingUpdated = true
	if p.cm.HasChanged("spot-prices", p.spotPrices) {
		log.FromContext(ctx).WithValues(
			"instance-type-count", len(p.spotPrices),
			"offering-count", totalOfferings).V(1).Info("updated spot pricing with instance types and offerings")
	}
	return nil
}

func (p *DefaultProvider) LivenessProbe(_ *http.Request) error {
	// ensure we don't deadlock and nolint for the empty critical section
	p.muOnDemand.Lock()
	p.muSpot.Lock()
	p.muWindows.Lock()
	//nolint: staticcheck
	p.muOnDemand.Unlock()
	p.muSpot.Unlock()
	p.muWindows.Unlock()
	return nil
}

func populateInitialSpotPricing(pricing map[ec2types.InstanceType]float64) map[ec2types.InstanceType]zonal {
	m := map[ec2types.InstanceType]zonal{}
	for it, price := range pricing {
		m[it] = newZonalPricing(price)
	}
	return m
}

func (p *DefaultProvider) Reset() {
	// see if we've got region specific pricing data
	staticPricing, ok := initialOnDemandPrices[p.region]
	if !ok {
		// and if not, fall back to the always available us-east-1
		staticPricing = initialOnDemandPrices["us-east-1"]
	}

	p.onDemandPrices = staticPricing
	// default our spot pricing to the same as the on-demand pricing until a price update
	p.spotPrices = populateInitialSpotPricing(staticPricing)
	p.spotPricingUpdated = false
	p.windowsInstanceTypes = nil
	p.windowsPricingResolved = false
}
