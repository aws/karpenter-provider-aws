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
	"context"
	"errors"
	"fmt"
	"sort"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/awslabs/operatorpkg/aws/middleware"
	"github.com/awslabs/operatorpkg/option"
	"github.com/awslabs/operatorpkg/serrors"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/utils/resources"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	"github.com/aws/karpenter-provider-aws/pkg/providers/arczonalshift"
	"github.com/aws/karpenter-provider-aws/pkg/utils"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
	"go.uber.org/multierr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/log"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/apis/v1alpha1"
	karpentermetrics "sigs.k8s.io/karpenter/pkg/metrics"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/batcher"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	karpopts "github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/capacityreservation"
	"github.com/aws/karpenter-provider-aws/pkg/providers/efa"
	instancefilter "github.com/aws/karpenter-provider-aws/pkg/providers/instance/filter"
	"github.com/aws/karpenter-provider-aws/pkg/providers/launchtemplate"
	"github.com/aws/karpenter-provider-aws/pkg/providers/placementgroup"
	"github.com/aws/karpenter-provider-aws/pkg/providers/subnet"

	"github.com/patrickmn/go-cache"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

const (
	// falling back to on-demand without flexibility risks insufficient capacity errors
	instanceTypeFlexibilityThreshold = 5
	// The maximum number of instance types to include in a Create request
	maxInstanceTypes = 60
)

var (
	instanceStateFilter = ec2types.Filter{
		Name: aws.String("instance-state-name"),
		Values: []string{
			string(ec2types.InstanceStateNamePending),
			string(ec2types.InstanceStateNameRunning),
			string(ec2types.InstanceStateNameStopping),
			string(ec2types.InstanceStateNameStopped),
			string(ec2types.InstanceStateNameShuttingDown),
		},
	}
)

type Provider interface {
	Create(context.Context, *v1.EC2NodeClass, *karpv1.NodeClaim, map[string]string, []*cloudprovider.InstanceType) (*Instance, error)
	// Retrieves instance from a cache with no TTL or EC2. This defaults to cache, use SkipCache to force an EC2 lookup.
	Get(context.Context, string, ...Options) (*Instance, error)
	List(context.Context) ([]*Instance, error)
	Delete(context.Context, string) error
	Reboot(context.Context, string, string) error
	CreateTags(context.Context, string, map[string]string) error
}

type options struct {
	SkipCache bool
}

type Options = option.Function[options]

var SkipCache = func(opts *options) {
	opts.SkipCache = true
}

type DefaultProvider struct {
	region                      string
	recorder                    events.Recorder
	ec2api                      sdk.EC2API
	unavailableOfferings        *awscache.UnavailableOfferings
	subnetProvider              subnet.Provider
	launchTemplateProvider      launchtemplate.Provider
	ec2Batcher                  *batcher.EC2API
	capacityReservationProvider capacityreservation.Provider
	placementGroupProvider      placementgroup.Provider
	zonalshiftProvider          arczonalshift.Provider
	instanceCache               *cache.Cache
	allocationStrategyProvider  AllocationStrategyProvider
	efaProvider                 efa.Provider
	prefixUnavailableSubnets    *cache.Cache
}

type DefaultProviderOpts = option.Function[DefaultProvider]

// WithEFAProvider decides whether instances are launched with EFA interfaces with p instead of efa.DefaultProvider.
// Pass the same Provider to the launch template resolver (amifamily.WithEFAProvider) so the EFA count recorded on the
// instance agrees with the interfaces the launch template attaches.
func WithEFAProvider(p efa.Provider) DefaultProviderOpts {
	return func(provider *DefaultProvider) {
		provider.efaProvider = p
	}
}

// WithAllocationStrategyProvider chooses CreateFleet allocation strategies with p instead of
// DefaultAllocationStrategyProvider.
func WithAllocationStrategyProvider(p AllocationStrategyProvider) DefaultProviderOpts {
	return func(provider *DefaultProvider) {
		provider.allocationStrategyProvider = p
	}
}

func NewDefaultProvider(
	ctx context.Context,
	region string,
	recorder events.Recorder,
	ec2api sdk.EC2API,
	unavailableOfferings *awscache.UnavailableOfferings,
	subnetProvider subnet.Provider,
	launchTemplateProvider launchtemplate.Provider,
	capacityReservationProvider capacityreservation.Provider,
	placementGroupProvider placementgroup.Provider,
	zonalshiftProvider arczonalshift.Provider,
	instanceCache *cache.Cache,
	prefixUnavailableSubnets *cache.Cache,
	opts ...DefaultProviderOpts,
) *DefaultProvider {
	provider := &DefaultProvider{
		region:                      region,
		recorder:                    recorder,
		ec2api:                      ec2api,
		unavailableOfferings:        unavailableOfferings,
		subnetProvider:              subnetProvider,
		launchTemplateProvider:      launchTemplateProvider,
		ec2Batcher:                  batcher.EC2(ctx, ec2api),
		capacityReservationProvider: capacityReservationProvider,
		placementGroupProvider:      placementGroupProvider,
		zonalshiftProvider:          zonalshiftProvider,
		instanceCache:               instanceCache,
		allocationStrategyProvider:  DefaultAllocationStrategyProvider{},
		efaProvider:                 efa.DefaultProvider{},
		prefixUnavailableSubnets:    prefixUnavailableSubnets,
	}
	for _, opt := range opts {
		opt(provider)
	}
	return provider
}

// errPreAttachUnsatisfiable reports that EC2 refused the launch because the pre-attached
// address request could not be satisfied, while saying nothing about whether a launch carrying
// no address request would succeed. It is the trigger for the degrade in Create, and it never
// reaches a caller: Create either degrades successfully or replaces it with the real launch
// failure from the second attempt.
var errPreAttachUnsatisfiable = errors.New("pre-attached address request unsatisfiable")

func (p *DefaultProvider) Create(ctx context.Context, nodeClass *v1.EC2NodeClass, nodeClaim *karpv1.NodeClaim, tags map[string]string, instanceTypes []*cloudprovider.InstanceType) (*Instance, error) {
	instanceTypes, err := p.filterInstanceTypes(ctx, instanceTypes, nodeClaim)
	if err != nil {
		return nil, err
	}
	capacityType := getCapacityType(nodeClaim, instanceTypes)
	tenancyType := getTenancyType(nodeClaim)
	fleetInstance, err := p.launchInstance(ctx, nodeClass, nodeClaim, capacityType, instanceTypes, tags, tenancyType, false)
	if awserrors.IsLaunchTemplateNotFound(err) {
		// retry once if launch template is not found. This allows karpenter to generate a new LT if the
		// cache was out-of-sync on the first try
		fleetInstance, err = p.launchInstance(ctx, nodeClass, nodeClaim, capacityType, instanceTypes, tags, tenancyType, false)
	}
	if errors.Is(err, errPreAttachUnsatisfiable) {
		// Degrade to today rather than retry the pre-attach. Dropping the address fields leaves
		// the network-interface payload identical to a cluster that never asked for pre-attach,
		// so IPAM reconciles afterwards exactly as it does without the feature. One in-flight
		// attempt only: a second refusal is a launch failure rather than a pre-attach failure
		// and has to surface.
		log.FromContext(ctx).V(1).Info("degrading to a count-free launch, pre-attach request was unsatisfiable")
		fleetInstance, err = p.launchInstance(ctx, nodeClass, nodeClaim, capacityType, instanceTypes, tags, tenancyType, true)
	}
	if err != nil {
		return nil, err
	}

	var opts []NewInstanceFromFleetOpts
	if capacityType == karpv1.CapacityTypeReserved {
		capacityReservationDetails := p.getCapacityReservationDetailsForInstance(
			string(fleetInstance.InstanceType),
			*fleetInstance.LaunchTemplateAndOverrides.Overrides.AvailabilityZone,
			instanceTypes,
		)
		opts = append(opts, WithCapacityReservationDetails(capacityReservationDetails))
	}

	if efaCount := p.getEFACountForInstance(string(fleetInstance.InstanceType), instanceTypes, nodeClass, nodeClaim); efaCount > 0 {
		opts = append(opts, WithEFACount(efaCount))
	}

	return NewInstanceFromFleet(
		fleetInstance,
		capacityType,
		tags,
		tenancyType,
		opts...,
	), nil
}

func (p *DefaultProvider) Get(ctx context.Context, id string, opts ...Options) (*Instance, error) {
	skipCache := option.Resolve(opts...).SkipCache
	if i, ok := p.instanceCache.Get(id); ok {
		inst := i.(*Instance)
		// During a zonal shift, return cached data for instances in the shifted zone to avoid
		// DescribeInstances calls that could cause retry storms against the impaired AZ
		if inst.ZoneID != "" && p.zonalshiftProvider.IsZonalShifted(ctx, inst.ZoneID) {
			return inst, nil
		}
		if !skipCache {
			return inst, nil
		}
	}
	out, err := p.ec2Batcher.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{id},
		Filters:     []ec2types.Filter{instanceStateFilter},
	})
	if awserrors.IsNotFound(err) {
		p.instanceCache.Delete(id)
		return nil, cloudprovider.NewNodeClaimNotFoundError(err)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to describe ec2 instances, %w", err)
	}
	instances, err := instancesFromOutput(ctx, out)
	if err != nil {
		return nil, fmt.Errorf("getting instances from output, %w", err)
	}
	if len(instances) != 1 {
		return nil, fmt.Errorf("expected a single instance, %w", err)
	}
	p.instanceCache.SetDefault(id, instances[id])
	return instances[id], nil
}

func (p *DefaultProvider) List(ctx context.Context) ([]*Instance, error) {
	var out = &ec2.DescribeInstancesOutput{}

	paginator := ec2.NewDescribeInstancesPaginator(p.ec2api, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("tag-key"),
				Values: []string{v1.NodePoolTagKey},
			},
			{
				Name:   aws.String("tag-key"),
				Values: []string{v1.NodeClassTagKey},
			},
			{
				Name:   aws.String(fmt.Sprintf("tag:%s", v1.EKSClusterNameTagKey)),
				Values: []string{karpopts.FromContext(ctx).ClusterName},
			},
			instanceStateFilter,
		},
		// MaxResults for DescribeInstances is capped at 1000
		MaxResults: lo.ToPtr[int32](1000),
	})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describing ec2 instances, %w", err)
		}
		out.Reservations = append(out.Reservations, page.Reservations...)
	}
	instances, err := instancesFromOutput(ctx, out)
	for id, it := range instances {
		p.instanceCache.SetDefault(id, it)
	}
	// Evict cached entries for instances no longer returned by EC2, unless they are in a
	// zonally-shifted AZ where DescribeInstances may not return them.
	for id, item := range p.instanceCache.Items() {
		if _, live := instances[id]; live {
			continue
		}
		if inst, ok := item.Object.(*Instance); ok && inst.ZoneID != "" && p.zonalshiftProvider.IsZonalShifted(ctx, inst.ZoneID) {
			continue
		}
		p.instanceCache.Delete(id)
	}
	return lo.Values(instances), cloudprovider.IgnoreNodeClaimNotFoundError(err)
}

func (p *DefaultProvider) Delete(ctx context.Context, id string) error {
	out, err := p.Get(ctx, id, SkipCache)
	if err != nil {
		return err
	}
	// During a zonal shift, Get() returns cached data without calling DescribeInstances.
	// We also skip TerminateInstances to avoid retry storms against the impaired AZ.
	if out.ZoneID != "" && p.zonalshiftProvider.IsZonalShifted(ctx, out.ZoneID) {
		return fmt.Errorf("instance %s is in zonally shifted availability zone %s (%s), skipping termination", id, out.Zone, out.ZoneID)
	}
	// Check if the instance is already shutting-down to reduce the number of terminate-instance calls we make thereby
	// reducing our overall QPS. Due to EC2's eventual consistency model, the result of the terminate-instance or
	// describe-instance call may return a not found error even when the instance is not terminated -
	// https://docs.aws.amazon.com/ec2/latest/devguide/eventual-consistency.html. In this case, the instance will get
	// picked up by the garbage collection controller and will be cleaned up eventually.
	if out.State != ec2types.InstanceStateNameShuttingDown {
		if _, err := p.ec2Batcher.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
			InstanceIds: []string{id},
		}); err != nil {
			// Intentional zonal-shift skips return earlier and are deliberately not counted here.
			InstanceTerminationFailuresTotal.Inc(map[string]string{
				zoneLabel:   out.Zone,
				zoneIDLabel: out.ZoneID,
			})
			return err
		}
	}
	return nil
}

// Reboot restarts the instance in place via ec2:RebootInstances.
// EC2 has no client token; restart safety is handled by the reboot controller.
func (p *DefaultProvider) Reboot(ctx context.Context, id string, operationID string) error {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("id", id, "operation-id", operationID))
	// Get populates the cache with the instance's zone for the zonal-shift guard below.
	out, err := p.Get(ctx, id)
	if err != nil {
		return err
	}
	// Avoid rebooting instances during zonal shift
	if out.ZoneID != "" && p.zonalshiftProvider.IsZonalShifted(ctx, out.ZoneID) {
		return fmt.Errorf("instance %s is in zonally shifted availability zone %s (%s), skipping reboot", id, out.Zone, out.ZoneID)
	}
	if _, err := p.ec2api.RebootInstances(ctx, &ec2.RebootInstancesInput{
		InstanceIds: []string{id},
	}); err != nil {
		if awserrors.IsNotFound(err) {
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("rebooting instance, %w", err))
		}
		// A missing ec2:RebootInstances permission won't fix itself, so fail the reboot instead of retrying it.
		if awserrors.IsUnauthorizedOperationError(err) {
			return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("rebooting instance, %w", err))
		}
		return fmt.Errorf("rebooting instance, %w", err)
	}
	return nil
}

func (p *DefaultProvider) CreateTags(ctx context.Context, id string, tags map[string]string) error {
	// Check the instance cache for zonal shift status before making the API call.
	// During a zonal shift, CreateTags calls to the impaired AZ can cause retry storms.
	if i, ok := p.instanceCache.Get(id); ok {
		if inst := i.(*Instance); inst.ZoneID != "" && p.zonalshiftProvider.IsZonalShifted(ctx, inst.ZoneID) {
			return fmt.Errorf("instance %s is in zonally shifted availability zone %s (%s), skipping tag creation", id, inst.Zone, inst.ZoneID)
		}
	}
	ec2Tags := lo.MapToSlice(tags, func(key, value string) ec2types.Tag {
		return ec2types.Tag{Key: aws.String(key), Value: aws.String(value)}
	})
	if _, err := p.ec2api.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{id},
		Tags:      ec2Tags,
	}); err != nil {
		if awserrors.IsNotFound(err) {
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("tagging instance, %w", err))
		}
		return fmt.Errorf("tagging instance, %w", err)
	}
	return nil
}

func (p *DefaultProvider) filterInstanceTypes(ctx context.Context, instanceTypes []*cloudprovider.InstanceType, nodeClaim *karpv1.NodeClaim) ([]*cloudprovider.InstanceType, error) {
	rejectedInstanceTypes := map[string][]*cloudprovider.InstanceType{}
	reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
	for _, filter := range []instancefilter.Filter{
		instancefilter.CompatibleLaunchableFilter(reqs, nodeClaim.Spec.Resources.Requests),
		instancefilter.CapacityReservationTypeFilter(reqs),
		instancefilter.CapacityBlockFilter(reqs),
		instancefilter.ReservedOfferingFilter(reqs),
		instancefilter.ExoticInstanceTypeFilter(reqs),
		instancefilter.SpotOfferingFilter(reqs),
	} {
		remaining, rejected := filter.FilterReject(instanceTypes)
		if len(remaining) == 0 {
			return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("all requested instance types were unavailable during launch"))
		}
		if len(rejected) != 0 && filter.Name() != "compatible-launchable-filter" {
			rejectedInstanceTypes[filter.Name()] = rejected
		}
		instanceTypes = remaining
	}
	for filterName, its := range rejectedInstanceTypes {
		log.FromContext(ctx).WithValues("filter", filterName, "instance-types", utils.PrettySlice(lo.Map(its, func(i *cloudprovider.InstanceType, _ int) string { return i.Name }), 5)).V(1).Info("filtered out instance types from launch")
	}
	instanceTypes, err := cloudprovider.InstanceTypes(instanceTypes).Truncate(ctx, reqs, maxInstanceTypes)
	if err != nil {
		return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("truncating instance types based on the passed-in requirements, %w", err))
	}
	return instanceTypes, nil
}

//nolint:gocyclo
func (p *DefaultProvider) launchInstance(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	nodeClaim *karpv1.NodeClaim,
	capacityType string,
	instanceTypes []*cloudprovider.InstanceType,
	tags map[string]string,
	tenancyType string,
	disablePreAttach bool,
) (ec2types.CreateFleetInstance, error) {
	zonalSubnets, err := p.subnetProvider.ZonalSubnetsForLaunch(ctx, nodeClass, instanceTypes, capacityType)
	if err != nil {
		return ec2types.CreateFleetInstance{}, cloudprovider.NewCreateError(fmt.Errorf("getting subnets, %w", err), "SubnetResolutionFailed", "Error getting subnets")
	}

	// Get Launch Template Configs, which may differ due to GPU or Architecture requirements
	launchTemplateConfigs, err := p.getLaunchTemplateConfigs(ctx, nodeClass, nodeClaim, instanceTypes, zonalSubnets, capacityType, tags, tenancyType, p.prefixesUnavailable(zonalSubnets), disablePreAttach)
	if err != nil {
		reason, message := awserrors.ToReasonMessage(err)
		return ec2types.CreateFleetInstance{}, cloudprovider.NewCreateError(fmt.Errorf("getting launch template configs, %w", err), reason, fmt.Sprintf("Error getting launch template configs: %s", message))
	}
	if err := p.checkODFallback(nodeClaim, instanceTypes, launchTemplateConfigs); err != nil {
		log.FromContext(ctx).Error(err, "failed while checking on-demand fallback")
	}

	cfiBuilder := NewCreateFleetInputBuilder(capacityType, tags, launchTemplateConfigs).WithAllocationStrategyProvider(p.allocationStrategyProvider)
	if _, ok := nodeClaim.Annotations[v1alpha1.PriceOverlayAppliedAnnotationKey]; ok {
		cfiBuilder.WithOverlay()
	}
	if nodeClass.Spec.Context != nil && nodeClaim.Annotations[karpv1.NodeClaimMinValuesRelaxedAnnotationKey] != "true" {
		cfiBuilder.WithContextID(*nodeClass.Spec.Context)
	}
	if capacityType == karpv1.CapacityTypeReserved {
		crt := getCapacityReservationType(instanceTypes)
		if crt == nil {
			panic(fmt.Sprintf("%s label isn't set for instance types in reserved launch", v1.LabelCapacityReservationType))
		}
		cfiBuilder.WithCapacityReservationType(*crt, getCapacityReservationInterruptible(instanceTypes))
	}
	createFleetInput := cfiBuilder.Build(ctx, nodeClaim)

	createFleetOutput, err := p.ec2Batcher.CreateFleet(ctx, createFleetInput)
	p.subnetProvider.UpdateInflightIPs(createFleetInput, createFleetOutput, instanceTypes, lo.Values(zonalSubnets), capacityType)
	if err != nil {
		reason, message := awserrors.ToReasonMessage(err)
		if awserrors.IsLaunchTemplateNotFound(err) {
			for _, lt := range launchTemplateConfigs {
				p.launchTemplateProvider.InvalidateCache(ctx, aws.ToString(lt.LaunchTemplateSpecification.LaunchTemplateName), aws.ToString(lt.LaunchTemplateSpecification.LaunchTemplateId))
			}
			return ec2types.CreateFleetInstance{}, cloudprovider.NewCreateError(fmt.Errorf("launch templates not found when creating fleet request, %w", err), reason, fmt.Sprintf("Launch templates not found when creating fleet request: %s", message))
		}
		return ec2types.CreateFleetInstance{}, cloudprovider.NewCreateError(fmt.Errorf("creating fleet request, %w", err), reason, fmt.Sprintf("Error creating fleet request: %s", message))
	}
	// Resolve PG scope once upfront so updateUnavailableOfferingsCache doesn't need to re-resolve
	// from the NodeClass (which could change mid-launch).
	var pgOpts []awscache.UnavailableOfferingsOption
	var pgID string
	if pg, _ := p.placementGroupProvider.Get(ctx, nodeClass); pg != nil {
		pgID = pg.ID
		pgOpts = append(pgOpts, awscache.WithPlacementGroup(pg.ID))
		reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
		// Pick the lowest partition deterministically for ICE cache scoping.
		// When multiple partitions are allowed (e.g. IN [1, 3, 5]), we scope the ICE
		// to the partition we actually targeted. If it ICEs, only that partition is
		// marked unavailable and the provisioner generates a new NodeClaim.
		if partitionReq := reqs.Get(v1.LabelPlacementGroupPartition); partitionReq != nil {
			if values := partitionReq.Values(); len(values) > 0 {
				sort.Strings(values)
				pgOpts = append(pgOpts, awscache.WithPlacementGroupPartition(values[0]))
			}
		}
	}
	// A pre-attach request EC2 refuses for want of free aligned prefixes says nothing about
	// whether a launch carrying no address request would succeed. Measured on bead gc-pq2s7je:
	// the subnet that refused a /28 held 57 free addresses throughout, so the failure is
	// alignment and a plain launch gets its primary address. So while a pre-attach request is
	// still there to drop, the subnet is NOT marked unavailable and Create re-issues without
	// one. Marking it here, which is what the error's new ICE routing does on its own, would
	// take away the very subnet the degraded launch needs for the offering TTL.
	launched := len(createFleetOutput.Instances) > 0 && len(createFleetOutput.Instances[0].InstanceIds) > 0
	degrade := !launched && !disablePreAttach && nodeClass.Spec.PodNetworking.Enabled() &&
		lo.SomeBy(createFleetOutput.Errors, awserrors.IsInsufficientFreeIpv4AddressesOrPrefixes)

	p.updateUnavailableOfferingsCache(ctx, createFleetOutput.Errors, capacityType, nodeClaim, instanceTypes, zonalSubnets, aws.ToString(createFleetOutput.FleetId), pgID, pgOpts, degrade)
	if degrade {
		return ec2types.CreateFleetInstance{}, errPreAttachUnsatisfiable
	}
	if len(createFleetOutput.Instances) == 0 || len(createFleetOutput.Instances[0].InstanceIds) == 0 {
		requestID, _ := awsmiddleware.GetRequestIDMetadata(createFleetOutput.ResultMetadata)
		return ec2types.CreateFleetInstance{}, serrors.Wrap(
			combineFleetErrors(createFleetOutput.Errors),
			middleware.AWSRequestIDLogKey, requestID,
			middleware.AWSOperationNameLogKey, "CreateFleet",
			middleware.AWSServiceNameLogKey, "EC2",
			middleware.AWSStatusCodeLogKey, 200,
			middleware.AWSErrorCodeLogKey, "UnfulfillableCapacity",
		)
	}
	return createFleetOutput.Instances[0], nil
}

// prefixesUnavailable reports whether every subnet this launch may land in has refused an
// IPv4 prefix request inside the TTL. One launch template serves all of a fleet request's
// zonal overrides, so the addressing unit cannot be chosen per subnet.
func (p *DefaultProvider) prefixesUnavailable(zonalSubnets map[string]*subnet.Subnet) bool {
	if len(zonalSubnets) == 0 {
		return false
	}
	for _, s := range zonalSubnets {
		if _, ok := p.prefixUnavailableSubnets.Get(s.ID); !ok {
			return false
		}
	}
	return true
}

func (p *DefaultProvider) checkODFallback(nodeClaim *karpv1.NodeClaim, instanceTypes []*cloudprovider.InstanceType, launchTemplateConfigs []ec2types.FleetLaunchTemplateConfigRequest) error {
	// only evaluate for on-demand fallback if the capacity type for the request is OD and both OD and spot are allowed in requirements
	if class, _ := cloudprovider.CapacityTypeClassOf(getCapacityType(nodeClaim, instanceTypes)); class != cloudprovider.CapacityTypeClassOnDemand || !scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...).Get(karpv1.CapacityTypeLabelKey).Has(karpv1.CapacityTypeSpot) {
		return nil
	}

	// loop through the LT configs for currently considered instance types to get the flexibility count
	instanceTypeZones := map[string]struct{}{}
	for _, ltc := range launchTemplateConfigs {
		for _, override := range ltc.Overrides {
			instanceTypeZones[string(override.InstanceType)] = struct{}{}
		}
	}
	if len(instanceTypes) < instanceTypeFlexibilityThreshold {
		return fmt.Errorf("at least %d instance types are recommended when flexible to spot but requesting on-demand, "+
			"the current provisioning request only has %d instance type options", instanceTypeFlexibilityThreshold, len(instanceTypes))
	}
	return nil
}

func (p *DefaultProvider) getLaunchTemplateConfigs(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	nodeClaim *karpv1.NodeClaim,
	instanceTypes []*cloudprovider.InstanceType,
	zonalSubnets map[string]*subnet.Subnet,
	capacityType string,
	tags map[string]string,
	tenancyType string,
	prefixesUnavailable bool,
	disablePreAttach bool,
) ([]ec2types.FleetLaunchTemplateConfigRequest, error) {
	var launchTemplateConfigs []ec2types.FleetLaunchTemplateConfigRequest
	launchTemplates, err := p.launchTemplateProvider.EnsureAll(ctx, nodeClass, nodeClaim, instanceTypes, capacityType, tags, tenancyType, prefixesUnavailable, disablePreAttach)
	if err != nil {
		return nil, fmt.Errorf("getting launch templates, %w", err)
	}
	requirements := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
	requirements[karpv1.CapacityTypeLabelKey] = scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, capacityType)
	for _, launchTemplate := range launchTemplates {
		// When a LT is zone-scoped, restrict overrides to only that zone so
		// fleet doesn't attempt a cross-AZ launch. The override for subnets is
		// also removed as the ENIs in the launch template must declare this field.
		effectiveSubnets := zonalSubnets
		if launchTemplate.Zone != "" {
			if s, ok := zonalSubnets[launchTemplate.Zone]; ok {
				effectiveSubnets = map[string]*subnet.Subnet{launchTemplate.Zone: s}
			} else {
				continue
			}
		}
		launchTemplateConfig := ec2types.FleetLaunchTemplateConfigRequest{
			Overrides: p.getOverrides(launchTemplate.InstanceTypes, effectiveSubnets, requirements, launchTemplate.ImageID, launchTemplate.CapacityReservationID, launchTemplate.Zone != ""),
			LaunchTemplateSpecification: &ec2types.FleetLaunchTemplateSpecificationRequest{
				LaunchTemplateName: aws.String(launchTemplate.Name),
				Version:            aws.String("$Latest"),
			},
		}
		if len(launchTemplateConfig.Overrides) > 0 {
			launchTemplateConfigs = append(launchTemplateConfigs, launchTemplateConfig)
		}
	}
	if len(launchTemplateConfigs) == 0 {
		return nil, fmt.Errorf("no capacity offerings are currently available given the constraints")
	}
	return launchTemplateConfigs, nil
}

// getOverrides creates and returns launch template overrides for the cross product of InstanceTypes and subnets (with subnets being constrained by
// zones and the offerings in InstanceTypes)
func (p *DefaultProvider) getOverrides(
	instanceTypes []*cloudprovider.InstanceType,
	zonalSubnets map[string]*subnet.Subnet,
	reqs scheduling.Requirements,
	image, capacityReservationID string,
	skipSubnetInOverrides bool,
) []ec2types.FleetLaunchTemplateOverridesRequest {
	// Unwrap all the offerings to a flat slice that includes a pointer
	// to the parent instance type name
	type offeringWithParentName struct {
		*cloudprovider.Offering
		parentInstanceTypeName ec2types.InstanceType
	}
	var filteredOfferings []offeringWithParentName
	for _, it := range instanceTypes {
		ofs := it.Offerings.Compatible(reqs).Launchable()
		// If we are generating a launch template for a specific capacity reservation, we only want to include the offering
		// for that capacity reservation when generating overrides.
		if capacityReservationID != "" {
			ofs = ofs.Compatible(scheduling.NewRequirements(scheduling.NewRequirement(
				cloudprovider.ReservationIDLabel,
				corev1.NodeSelectorOpIn,
				capacityReservationID,
			)))
		}
		for _, o := range ofs {
			filteredOfferings = append(filteredOfferings, offeringWithParentName{
				Offering:               o,
				parentInstanceTypeName: ec2types.InstanceType(it.Name),
			})
		}
	}
	// Deduplicate offerings that differ only by partition number. The partition is set in the
	// launch template's Placement config, not in overrides, so multiple partition offerings for the
	// same (instanceType, zone) produce identical overrides and just waste CreateFleet payload.
	seen := map[string]bool{}
	filteredOfferings = lo.Filter(filteredOfferings, func(o offeringWithParentName, _ int) bool {
		key := fmt.Sprintf("%s/%s", o.parentInstanceTypeName, o.Zone())
		if seen[key] {
			return false
		}
		seen[key] = true
		return true
	})

	var overrides []ec2types.FleetLaunchTemplateOverridesRequest
	for _, offering := range filteredOfferings {
		subnet, ok := zonalSubnets[offering.Zone()]
		if !ok {
			continue
		}
		overrides = append(overrides, ec2types.FleetLaunchTemplateOverridesRequest{
			InstanceType: offering.parentInstanceTypeName,
			SubnetId:     lo.Ternary(!skipSubnetInOverrides, lo.ToPtr(subnet.ID), nil),
			ImageId:      lo.ToPtr(image),
			// This is technically redundant, but is useful if we have to parse insufficient capacity errors from
			// CreateFleet so that we can figure out the zone rather than additional API calls to look up the subnet
			AvailabilityZone: lo.ToPtr(subnet.Zone),
			// Priority settings for offerings take effect only when node overlays are defined.
			// Allocation strategies will be applied in the following order:
			// 1. On-demand instances (prioritized)
			// 2. Capacity-optimized Spot instances
			Priority: lo.ToPtr(float64(offering.Price)),
		})
	}
	return overrides
}

//nolint:gocyclo
func (p *DefaultProvider) updateUnavailableOfferingsCache(
	ctx context.Context,
	errs []ec2types.CreateFleetError,
	capacityType string,
	nodeClaim *karpv1.NodeClaim,
	instanceTypes []*cloudprovider.InstanceType,
	zonalSubnets map[string]*subnet.Subnet,
	fleetID string,
	pgID string,
	pgOpts []awscache.UnavailableOfferingsOption,
	degrading bool,
) {

	for _, err := range errs {
		// CreateFleet errors carry the zone name but not the zone ID, so resolve it from
		// the subnets the launch was built from.
		overrides := fleetOverrides(err.LaunchTemplateAndOverrides)
		zone := aws.ToString(overrides.AvailabilityZone)
		var zoneID string
		if s, ok := zonalSubnets[zone]; ok {
			zoneID = s.ZoneID
		}
		reason, _ := awserrors.ToReasonMessage(fmt.Errorf("%s: %s", aws.ToString(err.ErrorCode), aws.ToString(err.ErrorMessage)))
		InstanceLaunchFailuresTotal.Inc(map[string]string{
			zoneLabel:                          zone,
			zoneIDLabel:                        zoneID,
			karpentermetrics.CapacityTypeLabel: capacityType,
			karpentermetrics.ReasonLabel:       reason,
		})

		// The prefix refusal is routed through the shared subnet ICE path here, which is what
		// makes discovering it cost one call instead of an exponential ladder. It yields to the
		// degrade: when the caller is about to re-issue without the address fields, the subnet is
		// usable and must not be marked.
		if subnet := lo.FromPtr(overrides.SubnetId); (awserrors.IsInsufficientFreeAddressesInSubnet(err) ||
			(awserrors.IsInsufficientFreeIpv4AddressesOrPrefixes(err) && !degrading)) && subnet != "" {
			p.unavailableOfferings.MarkSubnetUnavailable(subnet)
			// When a Subnet is ICEd we update the subnet provider's availableIPAddressCache to ensure
			// this subnet is sorted last for future launches
			p.subnetProvider.UpdateICEdSubnet(subnet)
		}
		if subnet := lo.FromPtr(overrides.SubnetId); awserrors.IsInsufficientFreeIpv4AddressesOrPrefixes(err) && subnet != "" {
			p.prefixUnavailableSubnets.SetDefault(subnet, true)
		}
	}

	if capacityType != karpv1.CapacityTypeReserved {
		for _, err := range errs {
			overrides := fleetOverrides(err.LaunchTemplateAndOverrides)
			instanceType, zone := overrides.InstanceType, aws.ToString(overrides.AvailabilityZone)
			// Without an instance type and zone there is no offering to scope the ICE to
			if awserrors.IsUnfulfillableCapacity(err) && instanceType != "" && zone != "" {
				unavailableReason := map[string]string{
					"reason": lo.FromPtr(err.ErrorCode),
				}
				if fleetID != "" {
					unavailableReason["fleet-id"] = fleetID
				}
				// For spread placement groups, detect the 7-instance-per-AZ limit error.
				// When this limit is reached, mark all instance types in the AZ as unavailable
				// for this placement group, since the limit is per-AZ per-group (not per instance type).
				if awserrors.IsSpreadPlacementGroupLimitError(err) && pgID != "" {
					log.FromContext(ctx).WithValues(
						"placement-group-id", pgID,
						"zone", zone,
					).V(1).Info("spread placement group availability zone limit reached, marking all instance types unavailable for this placement group in availability zone")
					// Mark every instance type in this AZ as unavailable for this placement group.
					// Spread PGs don't have partitions, so we only scope by PG ID.
					for _, it := range instanceTypes {
						p.unavailableOfferings.MarkUnavailable(ctx, ec2types.InstanceType(it.Name), zone, capacityType, unavailableReason, awscache.WithPlacementGroup(pgID))
					}
					continue
				}
				// For all other ICE errors, scope the cache entry to the placement group
				// (and partition if targeted) so PG-specific ICEs don't block non-PG launches
				if len(pgOpts) > 0 {
					p.unavailableOfferings.MarkUnavailable(ctx, instanceType, zone, capacityType, unavailableReason, pgOpts...)
				} else {
					p.unavailableOfferings.MarkUnavailable(ctx, instanceType, zone, capacityType, unavailableReason)
				}
			}
			if awserrors.IsServiceLinkedRoleCreationNotPermitted(err) {
				p.unavailableOfferings.MarkCapacityTypeUnavailable(karpv1.CapacityTypeSpot)

				p.recorder.Publish(SpotServiceLinkedRoleCreationFailure(nodeClaim))
			}
		}
		return
	}

	// A reserved launch failure marks the offering in the shared UnavailableOfferings cache (which drives Available),
	// not the reservation manager (which tracks only capacity) — keeping a full-but-healthy reservation distinct from
	// an ICE'd one.
	for _, err := range errs {
		if !awserrors.IsUnfulfillableCapacity(err) {
			continue
		}
		if awserrors.IsSpreadPlacementGroupLimitError(err) {
			continue
		}
		overrides := fleetOverrides(err.LaunchTemplateAndOverrides)
		instanceType, zone := overrides.InstanceType, aws.ToString(overrides.AvailabilityZone)
		if instanceType == "" || zone == "" {
			continue
		}
		resID := reservedOfferingID(instanceType, zone, instanceTypes)
		if awserrors.IsReservationCapacityExceeded(err) {
			// A full reservation is out of capacity, not unhealthy, so we don't mark it ICE-unavailable (that would wrongly
			// flip Available=false for a healthy reservation). But we can't rely on the reservation manager already knowing
			// it's full: for a shared ODCR consumed by others, our cached availability count only refreshes on the next EC2
			// sync, so until then the offering still looks launchable and we'd re-attempt and ICE. Zero the count now so
			// scheduling stops selecting it until the sync corrects it.
			if resID != "" {
				p.capacityReservationProvider.SetAvailableInstanceCount(resID, 0)
			}
			continue
		}
		// Scope the ICE to the specific reservation ID, not the whole reserved capacity type in the zone, so one IODCR's
		// ICE doesn't poison sibling reservations of the same instance type + zone. The resolver keys reserved-offering
		// availability by reservation ID (see reserved_capacity_resolver.go).
		var opts []awscache.UnavailableOfferingsOption
		if resID != "" {
			opts = append(opts, awscache.WithReservationID(resID))
		}
		log.FromContext(ctx).WithValues(
			"reason", lo.FromPtr(err.ErrorCode),
			"instance-type", instanceType,
			"zone", zone,
			"capacity-type", karpv1.CapacityTypeReserved,
		).V(1).Info("marking reserved offering unavailable")
		p.unavailableOfferings.MarkUnavailable(ctx, instanceType, zone, karpv1.CapacityTypeReserved, map[string]string{
			"reason": lo.FromPtr(err.ErrorCode),
		}, opts...)
	}
}

// reservedOfferingID returns the reservation ID of the reserved offering matching the instance type and zone, or "" if
// none is found. Create-time filtering guarantees a single reservation per zone for a given launch, so the first match
// is unambiguous.
func reservedOfferingID(instanceType ec2types.InstanceType, zone string, instanceTypes []*cloudprovider.InstanceType) string {
	for _, it := range instanceTypes {
		if it.Name != string(instanceType) {
			continue
		}
		for _, o := range it.Offerings {
			if o.CapacityType() == karpv1.CapacityTypeReserved && o.Zone() == zone {
				return o.ReservationID()
			}
		}
	}
	return ""
}

func (p *DefaultProvider) getCapacityReservationDetailsForInstance(instance, zone string, instanceTypes []*cloudprovider.InstanceType) *CapacityReservationDetails {
	for _, it := range instanceTypes {
		if it.Name != instance {
			continue
		}
		for _, o := range it.Offerings {
			if o.CapacityType() != karpv1.CapacityTypeReserved || o.Zone() != zone {
				continue
			}
			// NOTE: Filtering at the beginning of Create ensures there's only a single reservation per zone, even when the NodeClass supports multiple.
			return &CapacityReservationDetails{
				ID:            o.ReservationID(),
				Type:          v1.CapacityReservationType(o.Requirements.Get(v1.LabelCapacityReservationType).Any()),
				Interruptible: o.Requirements.Get(v1.LabelCapacityReservationInterruptible).Any() == "true",
			}
		}
	}
	// note: this is an invariant that the caller must enforce, should not occur at runtime
	panic("reservation ID doesn't exist for reserved launch")
}

// getEFACountForInstance returns the EFA count for a specific instance type based on the NodeClass configurations and
// whether the EFA provider enables EFA for the NodeClaim. When EFA is on, every EFA interface the instance type supports
// is attached.
func (p *DefaultProvider) getEFACountForInstance(
	instanceType string,
	instanceTypes []*cloudprovider.InstanceType,
	nodeClass *v1.EC2NodeClass,
	nodeClaim *karpv1.NodeClaim,
) int {
	if !p.efaProvider.Enabled(nodeClaim, nodeClass) && nodeClass.NetworkInterfaces() == nil {
		return 0
	}
	for _, it := range instanceTypes {
		if it.Name != instanceType {
			continue
		}
		efaResource := it.Capacity[v1.ResourceEFA]
		if !resources.IsZero(efaResource) {
			return int(efaResource.Value())
		}
		return 0
	}
	// note: this is an invariant that the caller must enforce, should not occur at runtime
	panic(fmt.Sprintf("instance type %s not found in instance types list", instanceType))
}

// getTenancyType selects the tenancy for the nodeclaim.
// If both default and dedicated are allowed by the claim then it will select default tenancy.
func getTenancyType(nodeClaim *karpv1.NodeClaim) string {
	requirements := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)

	requirement := requirements.Get(v1.LabelInstanceTenancy)

	if requirement == nil {
		return string(ec2types.TenancyDefault)
	}

	for _, tenancyType := range []string{string(ec2types.TenancyDefault), string(ec2types.TenancyDedicated)} {
		if requirement.Has(tenancyType) {
			return tenancyType
		}
	}

	return string(ec2types.TenancyDefault)
}

// getCapacityType selects the capacity type based on the flexibility of the NodeClaim and the available offerings.
// Prioritization is as follows: reserved, spot, additional on-demand class capacity types, on-demand.
func getCapacityType(nodeClaim *karpv1.NodeClaim, instanceTypes []*cloudprovider.InstanceType) string {
	additionalOnDemand := lo.Without(cloudprovider.CapacityTypesOf(cloudprovider.CapacityTypeClassOnDemand), karpv1.CapacityTypeOnDemand)
	allowed := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...).Get(karpv1.CapacityTypeLabelKey)
	for _, capacityType := range append([]string{karpv1.CapacityTypeReserved, karpv1.CapacityTypeSpot}, additionalOnDemand...) {
		requirements := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
		if !requirements.Get(karpv1.CapacityTypeLabelKey).Has(capacityType) {
			continue
		}
		requirements[karpv1.CapacityTypeLabelKey] = scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, capacityType)
		for _, it := range instanceTypes {
			// Launchable, not Available: a full reservation would otherwise pin us to the reserved capacity type and
			// ICE, instead of falling back to on-demand/spot.
			if len(it.Offerings.Compatible(requirements).Launchable()) != 0 {
				return capacityType
			}
		}
	}
	// Without a launchable offering, fall back to the on-demand class capacity type the NodeClaim allows.
	if !allowed.Has(karpv1.CapacityTypeOnDemand) {
		if capacityType, ok := lo.Find(additionalOnDemand, allowed.Has); ok {
			return capacityType
		}
	}
	return karpv1.CapacityTypeOnDemand
}

func getCapacityReservationType(instanceTypes []*cloudprovider.InstanceType) *v1.CapacityReservationType {
	for _, it := range instanceTypes {
		for _, o := range it.Offerings {
			if o.Requirements.Has(v1.LabelCapacityReservationType) {
				return lo.ToPtr(v1.CapacityReservationType(o.Requirements.Get(v1.LabelCapacityReservationType).Any()))
			}
		}
	}
	return nil
}

func getCapacityReservationInterruptible(instanceTypes []*cloudprovider.InstanceType) bool {
	for _, it := range instanceTypes {
		for _, o := range it.Offerings {
			if o.Requirements.Has(v1.LabelCapacityReservationInterruptible) {
				return o.Requirements.Get(v1.LabelCapacityReservationInterruptible).Any() == "true"
			}
		}
	}
	return false
}

func instancesFromOutput(ctx context.Context, out *ec2.DescribeInstancesOutput) (map[string]*Instance, error) {
	if len(out.Reservations) == 0 {
		return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("instance not found"))
	}
	instances := lo.Flatten(lo.Map(out.Reservations, func(r ec2types.Reservation, _ int) []ec2types.Instance {
		return r.Instances
	}))
	if len(instances) == 0 {
		return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("instance not found"))
	}
	return lo.SliceToMap(instances, func(i ec2types.Instance) (string, *Instance) {
		inst := NewInstance(ctx, i)
		return inst.ID, inst
	}), nil
}

// fleetOverrides returns the launch template overrides from a CreateFleet error. They are optional on errors: EC2 omits
// them for errors that aren't tied to a single pool (e.g. InternalError), and the CreateFleet batcher synthesizes errors
// without them on partial fulfillment. Launched instances always carry them, so instances are read directly.
func fleetOverrides(ltao *ec2types.LaunchTemplateAndOverridesResponse) ec2types.FleetLaunchTemplateOverrides {
	return lo.FromPtr(lo.FromPtr(ltao).Overrides)
}

func combineFleetErrors(fleetErrs []ec2types.CreateFleetError) (errs error) {
	unique := sets.New[string]()
	for _, err := range fleetErrs {
		unique.Insert(fmt.Sprintf("%s: %s", aws.ToString(err.ErrorCode), aws.ToString(err.ErrorMessage)))
	}
	for errorCode := range unique {
		errs = multierr.Append(errs, errors.New(errorCode))
	}
	// If all the Fleet errors are ICE errors then we should wrap the combined error in the generic ICE error
	iceErrorCount := lo.CountBy(fleetErrs, func(err ec2types.CreateFleetError) bool {
		return awserrors.IsUnfulfillableCapacity(err) || awserrors.IsServiceLinkedRoleCreationNotPermitted(err)
	})
	if iceErrorCount == len(fleetErrs) {
		return cloudprovider.NewInsufficientCapacityError(fmt.Errorf("with fleet error(s), %w", errs))
	}
	reason, message := awserrors.ToReasonMessage(errs)
	return cloudprovider.NewCreateError(errs, reason, message)
}
