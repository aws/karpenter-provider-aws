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
	"context"
	"errors"
	"fmt"
	"sync"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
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
	"github.com/awslabs/operatorpkg/serrors"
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
	FilterForNodeClass(context.Context, []*cloudprovider.InstanceType, NodeClass) []*cloudprovider.InstanceType
	// ValidateKubeletExpressions evaluates the NodeClass' kubelet CEL expressions against every known instance
	// type and returns an error describing the first per-instance-type evaluation failure. A compile-only check
	// cannot catch these because the instance-type variables aren't known until an instance type is in hand.
	ValidateKubeletExpressions(context.Context, NodeClass) error
	// ValidateBlockDeviceMappingExpressions evaluates the NodeClass' CEL volumeSize values against every known
	// instance type, returning the first evaluation failure.
	ValidateBlockDeviceMappingExpressions(context.Context, NodeClass) error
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

//nolint:gocyclo
func (p *DefaultProvider) List(ctx context.Context, nodeClass NodeClass) ([]*cloudprovider.InstanceType, error) {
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

	key := p.cacheKey(nodeClass)
	var instanceTypes []*cloudprovider.InstanceType
	if item, ok := p.instanceTypesCache.Get(key); ok {
		// Ensure what's returned from this function is a shallow-copy of the slice (not a deep-copy of the data itself)
		// so that modifications to the ordering of the data don't affect the original
		instanceTypes = item.([]*cloudprovider.InstanceType)
	} else {
		item, err, _ := p.instanceTypesGroup.Do(key, func() (any, error) {
			// Another caller may have populated the cache while we were waiting to start the build
			if item, ok := p.instanceTypesCache.Get(key); ok {
				return item, nil
			}
			// The build runs on behalf of every caller sharing this key, so it shouldn't be canceled with the first one
			its, err := p.buildInstanceTypes(context.WithoutCancel(ctx), nodeClass)
			if err != nil {
				return nil, err
			}
			p.instanceTypesCache.SetDefault(key, its)
			return its, nil
		})
		if err != nil {
			return nil, err
		}
		instanceTypes = item.([]*cloudprovider.InstanceType)
	}
	// Offerings aren't cached along with the rest of the instance type info because reserved offerings need to have up to
	// date capacity information. Rather than incurring a cache miss each time an instance is launched into a reserved
	// offering (or terminated), offerings are injected to the cached instance types on each call. Note that on-demand and
	// spot offerings are still cached - only reserved offerings are generated each time.
	return p.offeringProvider.InjectOfferings(
		ctx,
		instanceTypes,
		p.instanceTypesInfo,
		nodeClass,
		p.allZones,
	), nil
}

// buildInstanceTypes resolves every known instance type for the NodeClass. Callers must hold the instance type info
// and offerings read locks.
func (p *DefaultProvider) buildInstanceTypes(ctx context.Context, nodeClass NodeClass) ([]*cloudprovider.InstanceType, error) {
	parsedKubelet, err := parseKubeletConfig(nodeClass)
	if err != nil {
		return nil, err
	}
	// Return resolution failure (e.g. a kubelet CEL expression that can't be evaluated for this instance type),
	// but skip the instance types the resolver excluded - those are a deliberate choice not to offer an
	// instance type, not a failure to resolve one.
	instanceTypes := make([]*cloudprovider.InstanceType, 0, len(p.instanceTypesInfo))
	for name := range p.instanceTypesInfo {
		it, err := p.get(ctx, nodeClass, name, parsedKubelet)
		if err != nil {
			return nil, err
		}
		// A nil instance type with no error is the Resolver declining to offer this one; skip it.
		if it == nil {
			continue
		}
		instanceTypes = append(instanceTypes, it)
	}
	return instanceTypes, nil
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
		instanceType, _ = lo.Find(item.([]*cloudprovider.InstanceType), func(i *cloudprovider.InstanceType) bool {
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

// parseKubeletConfig decodes the NodeClass' kubelet config and refuses one the validator rejects, failing
// rather than falling back to empty defaults in either case.
//
// A decode failure means ValidateKubeletConfig accepted a config ParseKubeletConfig can't read. The
// validation controller reports the same decode error on the EC2NodeClass as ValidationSucceeded=False,
// so the reason is already visible to the user where they'd look for it; this error is what stops the
// undecodable config from being acted on in the meantime. The "ValidateKubeletConfig/ParseKubeletConfig
// invariant" specs in pkg/apis/v1 are what keep it from being reachable at all.
//
// The validation failure is the other direction: a config that decodes but holds a value the validator
// rejects. That one is reachable, because spec.kubelet is stored unvalidated (the CRD schema is an open
// map) and the validation controller only reports the rejection on status, which nothing gates
// GetInstanceTypes on. Without this check such a config reaches the resolver from the provisioning,
// disruption, pricing and overlay controllers, and a value like evictionHard["memory.available"] = ""
// panics in resource.MustParse in computeEvictionSignal.
func parseKubeletConfig(nodeClass NodeClass) (*v1.ParsedKubeletConfig, error) {
	kc := nodeClass.KubeletConfiguration()
	parsed, err := v1.ParseKubeletConfig(kc)
	if err != nil {
		return nil, fmt.Errorf("parsing spec.kubelet, %w", err)
	}
	if errs := v1.ValidateKubeletConfig(kc); len(errs) > 0 {
		return nil, fmt.Errorf("validating spec.kubelet, %w", errors.Join(errs...))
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

// ValidateKubeletExpressions evaluates the NodeClass' kubelet CEL expressions against every known instance type.
// It returns the first evaluation failure encountered so the caller can surface it on the NodeClass status,
// rather than silently misconfiguring nodes at resolution time.
func (p *DefaultProvider) ValidateKubeletExpressions(ctx context.Context, nodeClass NodeClass) error {
	kc := nodeClass.KubeletConfiguration()
	if kc == nil {
		return nil
	}
	// The kubelet config is an open map; parse it once into the typed struct the per-instance-type
	// evaluators read from, then reuse it for the expression check below. A parse error means there's
	// nothing to evaluate.
	parsed, err := v1.ParseKubeletConfig(kc)
	if err != nil {
		return nil
	}
	// If every kubelet value is a static literal there are no CEL expressions to evaluate, so skip the
	// per-instance-type loop entirely. The same applies when expressions are gated off -- the validation
	// controller has already rejected the NodeClass by this point.
	if !parsed.HasExpressions() || !options.FromContext(ctx).FeatureGates.NodeClassCEL {
		return nil
	}
	p.muInstanceTypesInfo.RLock()
	defer p.muInstanceTypesInfo.RUnlock()

	if len(p.instanceTypesInfo) == 0 {
		return ErrInstanceTypesNotHydrated
	}
	amiFamily := amifamily.GetAMIFamily(nodeClass.AMIFamily(), &amifamily.Options{})
	for _, info := range p.instanceTypesInfo {
		if err := p.evaluateKubeletExpressions(ctx, info, parsed, amiFamily, nodeClass.NetworkInterfaces()); err != nil {
			return err
		}
	}
	return nil
}

// ValidateBlockDeviceMappingExpressions evaluates the NodeClass' volumeSize CEL expressions against every known
// instance type. It returns the first evaluation failure so the caller can surface it on the NodeClass status,
// catching what a compile-only check can't: a result below 1 GiB, or an error that only some instance types hit.
func (p *DefaultProvider) ValidateBlockDeviceMappingExpressions(ctx context.Context, nodeClass NodeClass) error {
	// Without expressions there is nothing to evaluate. The same applies when expressions are gated off -- the
	// validation controller has already rejected the NodeClass by this point.
	if !lo.ContainsBy(nodeClass.BlockDeviceMappings(), func(bdm *v1.BlockDeviceMapping) bool {
		return bdm != nil && bdm.EBS.HasVolumeSizeExpression()
	}) || !options.FromContext(ctx).FeatureGates.NodeClassCEL {
		return nil
	}
	p.muInstanceTypesInfo.RLock()
	defer p.muInstanceTypesInfo.RUnlock()

	if len(p.instanceTypesInfo) == 0 {
		return ErrInstanceTypesNotHydrated
	}
	amiFamily := amifamily.GetAMIFamily(nodeClass.AMIFamily(), &amifamily.Options{})
	var podsPerCore *int32
	var maxPods *intstr.IntOrString
	if kc := nodeClass.KubeletConfiguration(); kc != nil {
		if parsed, err := v1.ParseKubeletConfig(kc); err == nil {
			podsPerCore, maxPods = parsed.PodsPerCore, parsed.MaxPods
		}
	}
	for _, info := range p.instanceTypesInfo {
		// Resolve through the same call Resolve makes, so max_pods holds exactly what it would at resolution time.
		resolvedMaxPods, err := resolveMaxPods(ctx, p.celEnv, info, maxPods, amiFamily, podsPerCore, nodeClass.NetworkInterfaces())
		if err != nil {
			return err
		}
		if _, err := amifamily.ResolveBlockDeviceMappings(ctx, p.celEnv, nodeClass.BlockDeviceMappings(), func() (kubeletcel.InstanceTypeVars, error) {
			return buildCELVars(ctx, info, amiFamily, resolvedMaxPods, podsPerCore, nodeClass.NetworkInterfaces()), nil
		}); err != nil {
			return serrors.Wrap(err, "instance-type", info.InstanceType)
		}
	}
	return nil
}

// evaluateKubeletExpressions evaluates all CEL expressions in the kubelet configuration against the given
// instance type's variables and returns an error describing the first expression that fails to evaluate,
// produces a negative result, or (for maxPods) overflows int32. It is used at validation time to surface
// per-instance-type evaluation failures that a compile-only check cannot catch. A nil return means every
// expression evaluated to a usable value for this instance type.
func (p *DefaultProvider) evaluateKubeletExpressions(ctx context.Context, info ec2types.InstanceTypeInfo, kc *v1.ParsedKubeletConfig, amiFamily amifamily.AMIFamily, networkInterfaces []*v1.NetworkInterface) error {
	if kc == nil {
		return nil
	}
	// Resolving maxPods evaluates its expression (against the default max_pods, since it can't self-reference)
	// and range-checks the result, so it doubles as validation of the maxPods field. This is the same call
	// Resolve makes, so an error here is exactly the error resolution would hit for this instance type.
	resolvedMaxPods, err := resolveMaxPods(ctx, p.celEnv, info, kc.MaxPods, amiFamily, kc.PodsPerCore, networkInterfaces)
	if err != nil {
		return err
	}
	// kubeReserved/systemReserved evaluate against the resolved maxPods. Building those vars is wasted work
	// when neither field holds an expression to evaluate against it.
	if !kc.HasResourceExpressions() {
		return nil
	}
	reservedVars := buildCELVars(ctx, info, amiFamily, resolvedMaxPods, kc.PodsPerCore, networkInterfaces)
	return evaluateResourceExpressions(p.celEnv, kc, reservedVars, info)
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
