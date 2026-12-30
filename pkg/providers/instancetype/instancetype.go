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

package instancetype

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/aws/karpenter-provider-aws/pkg/providers/arczonalshift"

	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	kubeletcel "github.com/aws/karpenter-provider-aws/pkg/cel"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/capacityreservation"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype/compatibility"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype/offering"
	"github.com/aws/karpenter-provider-aws/pkg/providers/placementgroup"
	"github.com/aws/karpenter-provider-aws/pkg/providers/pricing"

	"github.com/aws/karpenter-provider-aws/pkg/operator/options"

	"github.com/mitchellh/hashstructure/v2"
	"github.com/patrickmn/go-cache"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
	"golang.org/x/sync/singleflight"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"

	"github.com/aws/karpenter-provider-aws/pkg/providers/subnet"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"
)

// ErrInstanceTypesNotHydrated is returned when the instance-type cache is empty.
var ErrInstanceTypesNotHydrated = errors.New("no instance types found")

type NodeClass interface {
	client.Object
	AMIFamily() string
	AMIs() []v1.AMI
	BlockDeviceMappings() []*v1.BlockDeviceMapping
	CapacityReservations() []v1.CapacityReservation
	CPUOptions() *v1.CPUOptions
	EnclaveOptions() *v1.EnclaveOptions
	InstanceStorePolicy() *v1.InstanceStorePolicy
	NetworkInterfaces() []*v1.NetworkInterface
	KubeletConfiguration() v1.KubeletConfiguration
	PlacementGroupSelector() *v1.PlacementGroupSelector
	ZoneInfo() []v1.ZoneInfo
	ConnectionTracking() *v1.ConnectionTracking
}

type Provider interface {
	Get(context.Context, NodeClass, ec2types.InstanceType) (*cloudprovider.InstanceType, error)
	List(context.Context, NodeClass) ([]*cloudprovider.InstanceType, error)
	ListWithCELExclusions(context.Context, NodeClass) ([]*cloudprovider.InstanceType, CELExclusions, error)
	FilterForNodeClass(context.Context, []*cloudprovider.InstanceType, NodeClass) []*cloudprovider.InstanceType
	// ValidateNodeClassExpressions requires at least one known instance type to resolve all CEL expressions.
	ValidateNodeClassExpressions(context.Context, NodeClass) error
}

type DefaultProvider struct {
	ec2api                sdk.EC2API
	subnetProvider        subnet.Provider
	instanceTypesResolver Resolver

	// Values stored *before* considering insufficient capacity errors from the unavailableOfferings cache.
	// Fully initialized Instance Types are also cached based on the set of all instance types, zones, unavailableOfferings cache,
	// EC2NodeClass, and kubelet configuration from the NodePool

	muInstanceTypesInfo sync.RWMutex
	// TODO @engedaam: Look into only storing the needed EC2InstanceTypeInfo
	instanceTypesInfo map[ec2types.InstanceType]ec2types.InstanceTypeInfo

	muInstanceTypesOfferings sync.RWMutex
	instanceTypesOfferings   map[ec2types.InstanceType]sets.Set[string]
	allZones                 sets.Set[string]

	instanceTypesCache *cache.Cache
	// instanceTypesGroup dedupes concurrent cache-miss builds of the same instanceTypesCache key. Without it, every
	// caller that misses (e.g. hundreds of concurrent NodeClaim launches after the cache expires) builds its own copy
	// of every instance type.
	instanceTypesGroup      singleflight.Group
	discoveredCapacityCache *cache.Cache
	cm                      *pretty.ChangeMonitor

	placementGroupProvider placementgroup.Provider
	offeringProvider       *offering.DefaultProvider
	celEnv                 *kubeletcel.CELEnvironment
}

func NewDefaultProvider(
	instanceTypesCache *cache.Cache,
	offeringCache *cache.Cache,
	discoveredCapacityCache *cache.Cache,
	ec2api sdk.EC2API,
	subnetProvider subnet.Provider,
	pricingProvider pricing.Provider,
	capacityReservationProvider capacityreservation.Provider,
	placementGroupProvider placementgroup.Provider,
	unavailableOfferingsCache *awscache.UnavailableOfferings,
	instanceTypesResolver Resolver,
	zonalshiftProvider arczonalshift.Provider,
	kubeClient client.Client,
	celEnv *kubeletcel.CELEnvironment,
	additionalResolvers ...offering.OfferingResolver,
) *DefaultProvider {
	p := &DefaultProvider{
		ec2api:                  ec2api,
		subnetProvider:          subnetProvider,
		instanceTypesInfo:       map[ec2types.InstanceType]ec2types.InstanceTypeInfo{},
		instanceTypesOfferings:  map[ec2types.InstanceType]sets.Set[string]{},
		instanceTypesResolver:   instanceTypesResolver,
		instanceTypesCache:      instanceTypesCache,
		discoveredCapacityCache: discoveredCapacityCache,
		cm:                      pretty.NewChangeMonitor(),
		placementGroupProvider:  placementGroupProvider,
		celEnv:                  celEnv,
		offeringProvider: offering.NewDefaultProvider(
			pricingProvider,
			capacityReservationProvider,
			placementGroupProvider,
			unavailableOfferingsCache,
			offeringCache,
			zonalshiftProvider,
			kubeClient,
			additionalResolvers...,
		),
	}
	return p
}

type instanceTypeList struct {
	types      []*cloudprovider.InstanceType
	exclusions CELExclusions
}

type celExclusion struct {
	name         string
	requirements scheduling.Requirements
	cause        error
}

func (e *celExclusion) Error() string { return e.cause.Error() }
func (e *celExclusion) Unwrap() error { return e.cause }

// CELExclusions belongs to the cached NodeClass result and is shared by all its NodePools.
type CELExclusions []*celExclusion

// WarningFor only reports excluded types that the NodePool could otherwise select.
func (exclusions CELExclusions) WarningFor(pool *karpv1.NodePool) string {
	if len(exclusions) == 0 {
		return ""
	}
	requirements := scheduling.NewNodeSelectorRequirementsWithMinValues(pool.Spec.Template.Spec.Requirements...)
	requirements.Add(scheduling.NewLabelRequirements(pool.Spec.Template.Labels).Values()...)
	var names []string
	var example error
	for _, excluded := range exclusions {
		if excluded.requirements.Intersects(requirements) != nil {
			continue
		}
		if example == nil {
			example = excluded.cause
		}
		names = append(names, excluded.name)
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("Excluded %d instance type(s) after NodeClass CEL resolution failures (%s): %v", len(names), pretty.Slice(names, 5), example)
}

func (p *DefaultProvider) List(ctx context.Context, nodeClass NodeClass) ([]*cloudprovider.InstanceType, error) {
	instanceTypes, _, err := p.ListWithCELExclusions(ctx, nodeClass)
	return instanceTypes, err
}

// ListWithCELExclusions returns per-type failures even when no usable types remain.
//
//nolint:gocyclo
func (p *DefaultProvider) ListWithCELExclusions(ctx context.Context, nodeClass NodeClass) ([]*cloudprovider.InstanceType, CELExclusions, error) {
	p.muInstanceTypesInfo.RLock()
	p.muInstanceTypesOfferings.RLock()
	defer p.muInstanceTypesInfo.RUnlock()
	defer p.muInstanceTypesOfferings.RUnlock()

	if len(p.instanceTypesInfo) == 0 {
		return nil, nil, fmt.Errorf("no instance types found")
	}
	if len(p.instanceTypesOfferings) == 0 {
		return nil, nil, fmt.Errorf("no instance types offerings found")
	}
	if len(nodeClass.ZoneInfo()) == 0 {
		return nil, nil, fmt.Errorf("no subnets found")
	}

	key := p.cacheKey(nodeClass)
	var result instanceTypeList
	if item, ok := p.instanceTypesCache.Get(key); ok {
		// Ensure what's returned from this function is a shallow-copy of the slice (not a deep-copy of the data itself)
		// so that modifications to the ordering of the data don't affect the original
		result = item.(instanceTypeList)
	} else {
		item, err, _ := p.instanceTypesGroup.Do(key, func() (any, error) {
			// Another caller may have populated the cache while we were waiting to start the build
			if item, ok := p.instanceTypesCache.Get(key); ok {
				return item, nil
			}
			// The build runs on behalf of every caller sharing this key, so it shouldn't be canceled with the first one
			built, err := p.buildInstanceTypes(context.WithoutCancel(ctx), nodeClass)
			if err == nil {
				p.instanceTypesCache.SetDefault(key, built)
			}
			return built, err
		})
		result = item.(instanceTypeList)
		if err != nil {
			return nil, result.exclusions, err
		}
	}
	// Offerings aren't cached along with the rest of the instance type info because reserved offerings need to have up to
	// date capacity information. Rather than incurring a cache miss each time an instance is launched into a reserved
	// offering (or terminated), offerings are injected to the cached instance types on each call. Note that on-demand and
	// spot offerings are still cached - only reserved offerings are generated each time.
	return p.offeringProvider.InjectOfferings(
		ctx,
		result.types,
		p.instanceTypesInfo,
		nodeClass,
		p.allZones,
	), result.exclusions, nil
}

// buildInstanceTypes resolves every known instance type for the NodeClass. Callers must hold the instance type info
// and offerings read locks.
func (p *DefaultProvider) buildInstanceTypes(ctx context.Context, nodeClass NodeClass) (instanceTypeList, error) {
	parsedKubelet, err := parseKubeletConfig(nodeClass)
	if err != nil {
		return instanceTypeList{}, err
	}
	// Per-instance-type CEL failures exclude that type. Other resolver errors remain fatal.
	instanceTypes := make([]*cloudprovider.InstanceType, 0, len(p.instanceTypesInfo))
	var resolutionErr error
	var exclusions CELExclusions
	for name := range p.instanceTypesInfo {
		it, err := p.get(ctx, nodeClass, name, parsedKubelet)
		if errors.Is(err, kubeletcel.ErrInstanceTypeResolution) {
			if resolutionErr == nil {
				resolutionErr = err
			}
			if excluded, ok := errors.AsType[*celExclusion](err); ok {
				exclusions = append(exclusions, excluded)
			}
			continue
		}
		if err != nil {
			return instanceTypeList{}, err
		}
		// A nil instance type with no error is the Resolver declining to offer this one; skip it.
		if it == nil {
			continue
		}
		instanceTypes = append(instanceTypes, it)
	}
	// Sort once before sharing the cached slice so event text and examples are stable.
	slices.SortFunc(exclusions, func(a, b *celExclusion) int { return cmp.Compare(a.name, b.name) })
	result := instanceTypeList{types: instanceTypes, exclusions: exclusions}
	if len(instanceTypes) == 0 && resolutionErr != nil {
		return result, resolutionErr
	}
	return result, nil
}

func (p *DefaultProvider) Get(ctx context.Context, nodeClass NodeClass, name ec2types.InstanceType) (*cloudprovider.InstanceType, error) {
	p.muInstanceTypesInfo.RLock()
	p.muInstanceTypesOfferings.RLock()
	defer p.muInstanceTypesInfo.RUnlock()
	defer p.muInstanceTypesOfferings.RUnlock()

	if len(p.instanceTypesInfo) == 0 {
		return nil, fmt.Errorf("no instance types found")
	}
	if len(p.instanceTypesOfferings) == 0 {
		return nil, fmt.Errorf("no instance types offerings found")
	}
	if len(nodeClass.ZoneInfo()) == 0 {
		return nil, fmt.Errorf("no subnets found")
	}
	var instanceType *cloudprovider.InstanceType
	if item, ok := p.instanceTypesCache.Get(p.cacheKey(nodeClass)); ok {
		instanceType, _ = lo.Find(item.(instanceTypeList).types, func(i *cloudprovider.InstanceType) bool {
			return ec2types.InstanceType(i.Name) == name
		})
	}
	if instanceType == nil {
		parsedKubelet, err := parseKubeletConfig(nodeClass)
		if err != nil {
			return nil, err
		}
		instanceType, err = p.get(ctx, nodeClass, name, parsedKubelet)
		if err != nil {
			return nil, err
		}
		// The Resolver declined to offer this instance type. Get looks up one named instance type and its
		// callers dereference the result, so "not offered" is reported as a failed lookup rather than passed
		// back as a nil instance type.
		if instanceType == nil {
			return nil, fmt.Errorf("failed to generate instance type %s", name)
		}
	}
	return p.offeringProvider.InjectOfferings(ctx, []*cloudprovider.InstanceType{instanceType}, p.instanceTypesInfo, nodeClass, p.allZones)[0], nil
}

// parseKubeletConfig decodes the NodeClass' kubelet config, failing rather than falling back to empty
// defaults when it won't decode.
//
// A failure here means ValidateKubeletConfig accepted a config ParseKubeletConfig can't read. The
// validation controller reports the same decode error on the EC2NodeClass as ValidationSucceeded=False,
// so the reason is already visible to the user where they'd look for it; this error is what stops the
// undecodable config from being acted on in the meantime. The "ValidateKubeletConfig/ParseKubeletConfig
// invariant" specs in pkg/apis/v1 are what keep it from being reachable at all.
func parseKubeletConfig(nodeClass NodeClass) (*v1.ParsedKubeletConfig, error) {
	parsed, err := v1.ParseKubeletConfig(nodeClass.KubeletConfiguration())
	if err != nil {
		return nil, fmt.Errorf("parsing spec.kubelet, %w", err)
	}
	return parsed, nil
}

func (p *DefaultProvider) get(ctx context.Context, nodeClass NodeClass, name ec2types.InstanceType, parsedKubelet *v1.ParsedKubeletConfig) (*cloudprovider.InstanceType, error) {
	info, ok := p.instanceTypesInfo[name]
	if !ok {
		return nil, fmt.Errorf("instance type %s not found in cache", name)
	}
	it, err := p.instanceTypesResolver.Resolve(ctx, info, p.instanceTypesOfferings[info.InstanceType].UnsortedList(), nodeClass, parsedKubelet)
	if err != nil {
		return nil, fmt.Errorf("resolving instance type %s, %w", name, err)
	}
	// A nil instance type with no error is the Resolver declining to offer this instance type at all. Pass it
	// through rather than erroring: List skips it, and Get turns it into a lookup failure. Returning early is
	// also required because everything below dereferences it.
	if it == nil {
		return nil, nil
	}
	if cached, ok := p.discoveredCapacityCache.Get(discoveredCapacityCacheKey(it.Name, nodeClass)); ok {
		var evictionHard map[string]string
		if parsedKubelet != nil {
			evictionHard = parsedKubelet.EvictionHard
		}
		applyDiscoveredMemoryCapacity(it, cached.(resource.Quantity), evictionHard)
	}
	InstanceTypeVCPU.Set(float64(lo.FromPtr(info.VCpuInfo.DefaultVCpus)), map[string]string{
		instanceTypeLabel: string(info.InstanceType),
	})
	InstanceTypeMemory.Set(float64(lo.FromPtr(info.MemoryInfo.SizeInMiB)*1024*1024), map[string]string{
		instanceTypeLabel: string(info.InstanceType),
	})
	return it, nil
}

// ENILimits returns the default ENI count and IPv4-addresses-per-ENI for an instance type, sourced from
// the live EC2 network info (DescribeInstanceTypes) held in the provider's cache. It returns ok=false when
// the instance type isn't present (e.g. the cache hasn't hydrated yet). This backs the amifamily resolver's
// CEL evaluation so that kubeReserved expressions in the launch template use the same live ENI values as the
// scheduler's reserved-capacity overhead calculation.
func (p *DefaultProvider) ENILimits(name string) (amifamily.ENILimits, bool) {
	p.muInstanceTypesInfo.RLock()
	defer p.muInstanceTypesInfo.RUnlock()

	info, ok := p.instanceTypesInfo[ec2types.InstanceType(name)]
	if !ok {
		return amifamily.ENILimits{}, false
	}
	defaultENIs, ipsPerENI := extractENILimits(info)
	return amifamily.ENILimits{DefaultENIs: int(defaultENIs), IPv4PerENI: int(ipsPerENI)}, true
}

// ErrBlockDeviceMappingExpression lets the controller retain the block-device-specific status reason.
var ErrBlockDeviceMappingExpression = errors.New("block device mapping expression failed")

// ValidateNodeClassExpressions checks that at least one instance type satisfies all configured CEL fields together.
func (p *DefaultProvider) ValidateNodeClassExpressions(ctx context.Context, nodeClass NodeClass) error {
	if !options.FromContext(ctx).FeatureGates.NodeClassCEL {
		return nil
	}
	parsed, err := parseKubeletConfig(nodeClass)
	if err != nil {
		return err
	}
	if !parsed.HasExpressions() && !lo.ContainsBy(nodeClass.BlockDeviceMappings(), func(bdm *v1.BlockDeviceMapping) bool {
		return bdm != nil && bdm.EBS.HasVolumeSizeExpression()
	}) {
		return nil
	}
	p.muInstanceTypesInfo.RLock()
	defer p.muInstanceTypesInfo.RUnlock()

	if len(p.instanceTypesInfo) == 0 {
		return ErrInstanceTypesNotHydrated
	}
	// Keep the example for each failure stable across reconciles so the status message doesn't churn.
	var kubeletFailure, volumeSizeFailure error
	for _, name := range slices.Sorted(maps.Keys(p.instanceTypesInfo)) {
		_, err := resolveNodeClassExpressions(ctx, p.celEnv, p.instanceTypesInfo[name], nodeClass, parsed)
		if !errors.Is(err, kubeletcel.ErrInstanceTypeResolution) {
			return err
		}
		if errors.Is(err, ErrBlockDeviceMappingExpression) {
			volumeSizeFailure = cmp.Or(volumeSizeFailure, err)
		} else {
			kubeletFailure = cmp.Or(kubeletFailure, err)
		}
	}
	// Prefer kubelet failures, matching resolution order. The wrapped error also determines the condition reason.
	return fmt.Errorf("no instance type can resolve all NodeClass CEL expressions: %w", cmp.Or(kubeletFailure, volumeSizeFailure))
}

func (p *DefaultProvider) cacheKey(nodeClass NodeClass) string {
	type zonePair struct {
		Zone   string
		ZoneID string
	}
	subnetZonesHash, _ := hashstructure.Hash(
		lo.UniqBy(nodeClass.ZoneInfo(), func(i v1.ZoneInfo) zonePair {
			return zonePair{Zone: i.Zone, ZoneID: i.ZoneID}
		}),
		hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true},
	)
	// Compute hash key against node class AMIs (used to force cache rebuild when AMIs change)
	amiHash, _ := hashstructure.Hash(nodeClass.AMIs(), hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	return fmt.Sprintf("%016x-%016x-%s",
		amiHash,
		subnetZonesHash,
		p.instanceTypesResolver.CacheKey(nodeClass),
	)
}

func (p *DefaultProvider) UpdateInstanceTypes(ctx context.Context) error {
	// DO NOT REMOVE THIS LOCK ----------------------------------------------------------------------------
	// We lock here so that multiple callers to getInstanceTypeOfferings do not result in cache misses and multiple
	// calls to EC2 when we could have just made one call.
	p.muInstanceTypesInfo.Lock()
	defer p.muInstanceTypesInfo.Unlock()

	var instanceTypes []ec2types.InstanceTypeInfo
	paginator := ec2.NewDescribeInstanceTypesPaginator(p.ec2api, &ec2.DescribeInstanceTypesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("supported-virtualization-type"),
				Values: []string{"hvm"},
			},
			{
				Name:   aws.String("processor-info.supported-architecture"),
				Values: []string{"x86_64", "arm64"},
			},
		},
		// MaxResults for DescribeInstanceTypes is capped at 100
		MaxResults: lo.ToPtr[int32](100),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describing instance types, %w", err)
		}
		instanceTypes = append(instanceTypes, page.InstanceTypes...)
	}

	if p.cm.HasChanged("instance-types", instanceTypes) {
		// Only update instanceTypesSeqNun with the instance types have been changed
		// This is to not create new keys with duplicate instance types option
		p.instanceTypesCache.Flush() // None of the cached instance type info is valid when the instance type info changes
		log.FromContext(ctx).WithValues("count", len(instanceTypes)).V(1).Info("discovered instance types")
	}
	p.instanceTypesInfo = lo.SliceToMap(instanceTypes, func(i ec2types.InstanceTypeInfo) (ec2types.InstanceType, ec2types.InstanceTypeInfo) {
		return i.InstanceType, i
	})
	return nil
}

func (p *DefaultProvider) UpdateInstanceTypeOfferings(ctx context.Context) error {
	// DO NOT REMOVE THIS LOCK ----------------------------------------------------------------------------
	// We lock here so that multiple callers to GetInstanceTypes do not result in cache misses and multiple
	// calls to EC2 when we could have just made one call. This lock is here because multiple callers to EC2 result
	// in A LOT of extra memory generated from the response for simultaneous callers.
	// TODO @joinnis: This can be made more efficient by holding a Read lock and only obtaining the Write if not in cache
	p.muInstanceTypesOfferings.Lock()
	defer p.muInstanceTypesOfferings.Unlock()

	// Get offerings from EC2
	instanceTypeOfferings := map[ec2types.InstanceType]sets.Set[string]{}

	paginator := ec2.NewDescribeInstanceTypeOfferingsPaginator(p.ec2api, &ec2.DescribeInstanceTypeOfferingsInput{
		LocationType: ec2types.LocationTypeAvailabilityZone,
		// MaxResults for DescribeInstanceTypeOfferings is capped at 1000
		MaxResults: lo.ToPtr[int32](1000),
	})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describing instance type zone offerings, %w", err)
		}

		for _, offering := range page.InstanceTypeOfferings {
			if _, ok := instanceTypeOfferings[offering.InstanceType]; !ok {
				instanceTypeOfferings[offering.InstanceType] = sets.New[string]()
			}
			instanceTypeOfferings[offering.InstanceType].Insert(lo.FromPtr(offering.Location))
		}
	}

	if p.cm.HasChanged("instance-type-offering", instanceTypeOfferings) {
		// Only update instanceTypesSeqNun with the instance type offerings  have been changed
		// This is to not create new keys with duplicate instance type offerings option
		p.instanceTypesCache.Flush() // None of the cached instance type info is valid when the instance type offerings info changes
		log.FromContext(ctx).WithValues("instance-type-count", len(instanceTypeOfferings)).V(1).Info("discovered offerings for instance types")
	}
	p.instanceTypesOfferings = instanceTypeOfferings

	allZones := sets.New[string]()
	for _, offeringZones := range instanceTypeOfferings {
		for zone := range offeringZones {
			allZones.Insert(zone)
		}
	}
	if p.cm.HasChanged("zones", allZones) {
		log.FromContext(ctx).WithValues("zones", allZones.UnsortedList()).V(1).Info("discovered zones")
	}
	p.allZones = allZones
	return nil
}

func (p *DefaultProvider) UpdateInstanceTypeCapacityFromNode(ctx context.Context, node *corev1.Node, nodeClaim *karpv1.NodeClaim, nodeClass NodeClass) error {
	// Get mappings for most recent AMIs
	instanceTypeName := node.Labels[corev1.LabelInstanceTypeStable]
	amiMap := amifamily.MapToInstanceTypes([]*cloudprovider.InstanceType{{
		Name:         instanceTypeName,
		Requirements: scheduling.NewLabelRequirements(node.Labels),
	}}, nodeClass.AMIs())
	// Ensure NodeClaim AMI is current
	if !lo.ContainsBy(amiMap[nodeClaim.Status.ImageID], func(i *cloudprovider.InstanceType) bool {
		return i.Name == instanceTypeName
	}) {
		return nil
	}

	key := discoveredCapacityCacheKey(instanceTypeName, nodeClass)
	actualCapacity := node.Status.Capacity.Memory()
	if cachedCapacity, ok := p.discoveredCapacityCache.Get(key); !ok || actualCapacity.Cmp(cachedCapacity.(resource.Quantity)) < 1 {
		// Update the capacity in the cache if it is less than or equal to the current cached capacity. We update when it's equal to refresh the TTL.
		p.discoveredCapacityCache.SetDefault(key, *actualCapacity)
		// Only log if we haven't discovered the capacity for the instance type yet or the discovered capacity is **less** than the cached capacity
		if !ok || actualCapacity.Cmp(cachedCapacity.(resource.Quantity)) < 0 {
			log.FromContext(ctx).WithValues("memory-capacity", actualCapacity, "instance-type", instanceTypeName).V(1).Info("updating discovered capacity cache")
		}
	}
	return nil
}

func (p *DefaultProvider) FilterForNodeClass(ctx context.Context, its []*cloudprovider.InstanceType, nodeClass NodeClass) []*cloudprovider.InstanceType {
	p.muInstanceTypesInfo.RLock()
	defer p.muInstanceTypesInfo.RUnlock()
	// Resolve the placement group for compatibility checking
	var pg *placementgroup.PlacementGroup
	if nodeClass.PlacementGroupSelector() != nil {
		pg, _ = p.placementGroupProvider.Get(ctx, nodeClass)
	}
	compatible := []*cloudprovider.InstanceType{}
	for _, it := range its {
		info, found := p.instanceTypesInfo[ec2types.InstanceType(it.Name)]
		if found && compatibility.IsCompatibleWithNodeClass(info, nodeClass, pg) {
			compatible = append(compatible, it)
		}
	}
	return compatible
}

func (p *DefaultProvider) Reset() {
	p.instanceTypesInfo = map[ec2types.InstanceType]ec2types.InstanceTypeInfo{}
	p.instanceTypesOfferings = map[ec2types.InstanceType]sets.Set[string]{}
	p.instanceTypesCache.Flush()
	p.discoveredCapacityCache.Flush()
	p.offeringProvider.ResetOverlayPrices()
}

func discoveredCapacityCacheKey(instanceType string, nodeClass NodeClass) string {
	amiHash, _ := hashstructure.Hash(nodeClass.AMIs(), hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	return fmt.Sprintf("%s-%016x", instanceType, amiHash)
}
