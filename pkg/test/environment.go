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

package test

import (
	"context"
	"net"
	"time"

	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	clock "k8s.io/utils/clock/testing"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeoverlay"

	"github.com/aws/karpenter-provider-aws/pkg/providers/arczonalshift"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	kubeletcel "github.com/aws/karpenter-provider-aws/pkg/cel"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/capacityreservation"
	"github.com/aws/karpenter-provider-aws/pkg/providers/efa"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instanceprofile"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancestatus"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype"
	"github.com/aws/karpenter-provider-aws/pkg/providers/launchtemplate"
	"github.com/aws/karpenter-provider-aws/pkg/providers/placementgroup"
	"github.com/aws/karpenter-provider-aws/pkg/providers/pricing"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/providers/securitygroup"
	ssmp "github.com/aws/karpenter-provider-aws/pkg/providers/ssm"
	"github.com/aws/karpenter-provider-aws/pkg/providers/subnet"
	"github.com/aws/karpenter-provider-aws/pkg/providers/version"
	"github.com/aws/karpenter-provider-aws/pkg/utils"

	coretest "sigs.k8s.io/karpenter/pkg/test"

	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func init() {
	karpv1.NormalizedLabels = lo.Assign(karpv1.NormalizedLabels, map[string]string{"topology.ebs.csi.aws.com/zone": corev1.LabelTopologyZone})
	coretest.SetDefaultNodeClassType(&v1.EC2NodeClass{})
}

type Environment struct {
	// Mock
	Clock             *clock.FakeClock
	EventRecorder     *coretest.EventRecorder
	InstanceTypeStore *nodeoverlay.InstanceTypeStore

	// API
	EC2API           *fake.EC2API
	EKSAPI           *fake.EKSAPI
	SSMAPI           *fake.SSMAPI
	IAMAPI           *fake.IAMAPI
	PricingAPI       *fake.PricingAPI
	ARCZonalShiftAPI *fake.ARCZonalShiftAPI

	// Cache
	AMICache                             *cache.Cache
	EC2Cache                             *cache.Cache
	InstanceTypeCache                    *cache.Cache
	InstanceCache                        *cache.Cache
	OfferingCache                        *cache.Cache
	UnavailableOfferingsCache            *awscache.UnavailableOfferings
	LaunchTemplateCache                  *cache.Cache
	SubnetCache                          *cache.Cache
	AvailableIPAdressCache               *cache.Cache
	SecurityGroupCache                   *cache.Cache
	InstanceProfileCache                 *cache.Cache
	RoleCache                            *cache.Cache
	SSMCache                             *cache.Cache
	DiscoveredCapacityCache              *cache.Cache
	CapacityReservationCache             *cache.Cache
	CapacityReservationAvailabilityCache *cache.Cache
	PlacementGroupCache                  *cache.Cache
	ValidationCache                      *awscache.Validation
	RecreationCache                      *cache.Cache
	ProtectedProfilesCache               *cache.Cache
	RootVolumeTaskCache                  *cache.Cache
	RootVolumeSnapshotCache              *cache.Cache

	// Providers
	CapacityReservationProvider *capacityreservation.DefaultProvider
	PlacementGroupProvider      *placementgroup.DefaultProvider
	InstanceTypesResolver       *instancetype.DefaultResolver
	InstanceTypesProvider       *instancetype.DefaultProvider
	InstanceProvider            *instance.DefaultProvider
	InstanceStatusProvider      *instancestatus.DefaultProvider
	RootVolumeProvider          *rootvolume.DefaultProvider
	SubnetProvider              *subnet.DefaultProvider
	SecurityGroupProvider       *securitygroup.DefaultProvider
	InstanceProfileProvider     *instanceprofile.DefaultProvider
	PricingProvider             *pricing.DefaultProvider
	AMIProvider                 *amifamily.DefaultProvider
	AMIResolver                 *amifamily.DefaultResolver
	VersionProvider             *version.DefaultProvider
	LaunchTemplateProvider      *launchtemplate.DefaultProvider
	SSMProvider                 *ssmp.DefaultProvider
	ZonalShiftProvider          *arczonalshift.DefaultProvider
	CELEnvironment              *kubeletcel.CELEnvironment
}

func NewEnvironment(ctx context.Context, env *coretest.Environment) *Environment {
	// Mock
	clock := clock.NewFakeClock(time.Now())
	store := nodeoverlay.NewInstanceTypeStore()

	// API
	ec2api := fake.NewEC2API()
	eksapi := fake.NewEKSAPI()
	ssmapi := fake.NewSSMAPI()
	iamapi := fake.NewIAMAPI()
	arczonalshiftapi := fake.NewARCZonalShiftAPI()

	// cache
	amiCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	ec2Cache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	instanceTypeCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	// Instance cache entries never expire. See comment in pkg/operator/operator.go.
	instanceCache := cache.New(cache.NoExpiration, cache.NoExpiration)
	offeringCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	discoveredCapacityCache := cache.New(awscache.DiscoveredCapacityCacheTTL, awscache.DefaultCleanupInterval)
	unavailableOfferingsCache := awscache.NewUnavailableOfferings()
	launchTemplateCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	subnetCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	availableIPAdressCache := cache.New(awscache.AvailableIPAddressTTL, awscache.DefaultCleanupInterval)
	securityGroupCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	instanceProfileCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	roleCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	protectedProfilesCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	rootVolumeTaskCache := cache.New(awscache.RootVolumeTasksTTL, awscache.DefaultCleanupInterval)
	rootVolumeSnapshotCache := cache.New(awscache.RootVolumeSnapshotsTTL, awscache.DefaultCleanupInterval)
	ssmCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	capacityReservationCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	capacityReservationAvailabilityCache := cache.New(24*time.Hour, awscache.DefaultCleanupInterval)
	placementGroupCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	placementGroupAvailabilityCache := cache.New(awscache.PlacementGroupAvailabilityTTL, awscache.DefaultCleanupInterval)
	validationCache := awscache.NewValidation(cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval))
	recreationCache := cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval)
	fakePricingAPI := &fake.PricingAPI{}
	eventRecorder := coretest.NewEventRecorder()

	// Providers
	pricingProvider := pricing.NewDefaultProvider(fakePricingAPI, ec2api, fake.DefaultRegion, false)
	subnetProvider := subnet.NewDefaultProvider(ec2api, subnetCache, availableIPAdressCache)
	securityGroupProvider := securitygroup.NewDefaultProvider(ec2api, securityGroupCache)
	versionProvider := version.NewDefaultProvider(env.KubernetesInterface, eksapi)
	// Ensure we're able to hydrate the version before starting any reliant controllers.
	// Version updates are hydrated asynchronously after this, in the event of a failure
	// the previously resolved value will be used.
	lo.Must0(versionProvider.UpdateVersion(ctx))
	instanceProfileProvider := instanceprofile.NewDefaultProvider(iamapi, instanceProfileCache, roleCache, protectedProfilesCache, fake.DefaultRegion)
	ssmProvider := ssmp.NewDefaultProvider(ssmapi, ssmCache)
	amiProvider := amifamily.NewDefaultProvider(clock, versionProvider, ssmProvider, ec2api, amiCache)
	placementGroupProvider := placementgroup.NewProvider(ec2api, placementGroupCache, placementGroupAvailabilityCache)
	// instanceTypesProvider is forward-declared so the resolver's ENI lookup can source live EC2 network
	// info rather than the static vpclimits table. The closure is only invoked at launch template
	// resolution time, after assignment below.
	celEnv := lo.Must(kubeletcel.NewEnvironment())
	var instanceTypesProvider *instancetype.DefaultProvider
	// The instance provider and the launch template resolver share one efa.Provider so their EFA counts agree.
	efaProvider := efa.DefaultProvider{}
	amiResolver := amifamily.NewDefaultResolver(fake.DefaultRegion, func(name string) (amifamily.ENILimits, bool) {
		if instanceTypesProvider == nil {
			return amifamily.ENILimits{}, false
		}
		return instanceTypesProvider.ENILimits(name)
	}, celEnv, amifamily.WithEFAProvider(efaProvider))
	instanceTypesResolver := instancetype.NewDefaultResolver(fake.DefaultRegion, celEnv)
	capacityReservationProvider := capacityreservation.NewProvider(ctx, ec2api, clock, capacityReservationCache, capacityReservationAvailabilityCache)
	zonalshiftProvider := arczonalshift.NewProvider(arczonalshiftapi, clock, "")
	instanceTypesProvider = instancetype.NewDefaultProvider(instanceTypeCache, offeringCache, discoveredCapacityCache, ec2api, subnetProvider, pricingProvider, capacityReservationProvider, placementGroupProvider, unavailableOfferingsCache, instanceTypesResolver, zonalshiftProvider, env.Client, celEnv)
	// Ensure we're able to hydrate instance types before starting any reliant controllers.
	// Instance type updates are hydrated asynchronously after this by controllers.
	lo.Must0(instanceTypesProvider.UpdateInstanceTypes(ctx))
	lo.Must0(instanceTypesProvider.UpdateInstanceTypeOfferings(ctx))
	instanceStatusProvider := instancestatus.NewDefaultProvider(ec2api, clock)
	rootVolumeProvider := rootvolume.NewDefaultProvider(ctx, ec2api, clock, lo.FromPtr(options.FromContext(ctx)).ClusterName, rootVolumeTaskCache, rootVolumeSnapshotCache)
	launchTemplateProvider := launchtemplate.NewDefaultProvider(
		ctx,
		launchTemplateCache,
		ec2api,
		eksapi,
		amiResolver,
		securityGroupProvider,
		subnetProvider,
		placementGroupProvider,
		lo.ToPtr("ca-bundle"),
		make(chan struct{}),
		net.ParseIP("10.0.100.10"),
		"https://test-cluster",
	)
	launchTemplateProvider.CABundle = lo.ToPtr("Y2EtYnVuZGxlCg==")
	launchTemplateProvider.ClusterCIDR.Store(lo.ToPtr("10.100.0.0/16"))
	launchTemplateProvider.KubeDNSIP = net.ParseIP("10.0.100.10")
	launchTemplateProvider.ClusterEndpoint = "https://test-cluster"
	instanceProvider := instance.NewDefaultProvider(
		ctx,
		"",
		eventRecorder,
		ec2api,
		unavailableOfferingsCache,
		subnetProvider,
		launchTemplateProvider,
		capacityReservationProvider,
		placementGroupProvider,
		zonalshiftProvider,
		instanceCache,
		validationCache,
		instance.WithEFAProvider(efaProvider),
	)

	return &Environment{
		Clock:             clock,
		EventRecorder:     eventRecorder,
		InstanceTypeStore: store,

		EC2API:           ec2api,
		EKSAPI:           eksapi,
		SSMAPI:           ssmapi,
		IAMAPI:           iamapi,
		PricingAPI:       fakePricingAPI,
		ARCZonalShiftAPI: arczonalshiftapi,

		AMICache:          amiCache,
		EC2Cache:          ec2Cache,
		InstanceTypeCache: instanceTypeCache,
		InstanceCache:     instanceCache,
		OfferingCache:     offeringCache,

		LaunchTemplateCache:                  launchTemplateCache,
		SubnetCache:                          subnetCache,
		AvailableIPAdressCache:               availableIPAdressCache,
		SecurityGroupCache:                   securityGroupCache,
		InstanceProfileCache:                 instanceProfileCache,
		RoleCache:                            roleCache,
		UnavailableOfferingsCache:            unavailableOfferingsCache,
		SSMCache:                             ssmCache,
		DiscoveredCapacityCache:              discoveredCapacityCache,
		CapacityReservationCache:             capacityReservationCache,
		CapacityReservationAvailabilityCache: capacityReservationAvailabilityCache,
		PlacementGroupCache:                  placementGroupCache,
		ValidationCache:                      validationCache,
		RecreationCache:                      recreationCache,
		ProtectedProfilesCache:               protectedProfilesCache,
		RootVolumeTaskCache:                  rootVolumeTaskCache,
		RootVolumeSnapshotCache:              rootVolumeSnapshotCache,

		CapacityReservationProvider: capacityReservationProvider,
		PlacementGroupProvider:      placementGroupProvider,
		InstanceTypesResolver:       instanceTypesResolver,
		InstanceTypesProvider:       instanceTypesProvider,
		InstanceProvider:            instanceProvider,
		InstanceStatusProvider:      instanceStatusProvider,
		RootVolumeProvider:          rootVolumeProvider,
		SubnetProvider:              subnetProvider,
		SecurityGroupProvider:       securityGroupProvider,
		LaunchTemplateProvider:      launchTemplateProvider,
		InstanceProfileProvider:     instanceProfileProvider,
		PricingProvider:             pricingProvider,
		AMIProvider:                 amiProvider,
		AMIResolver:                 amiResolver,
		VersionProvider:             versionProvider,
		SSMProvider:                 ssmProvider,
		ZonalShiftProvider:          zonalshiftProvider,
		CELEnvironment:              celEnv,
	}
}

func (env *Environment) Reset() {
	env.Clock.SetTime(time.Now())
	env.EC2API.Reset()
	env.EKSAPI.Reset()
	env.SSMAPI.Reset()
	env.IAMAPI.Reset()
	env.PricingAPI.Reset()
	env.ARCZonalShiftAPI.Reset()
	env.ZonalShiftProvider.Reset()
	env.PricingProvider.Reset()
	env.InstanceTypesProvider.Reset()

	env.AMICache.Flush()
	env.EC2Cache.Flush()
	env.InstanceCache.Flush()
	env.UnavailableOfferingsCache.Flush()
	env.OfferingCache.Flush()
	env.LaunchTemplateCache.Flush()
	env.SubnetCache.Flush()
	env.AvailableIPAdressCache.Flush()
	env.SecurityGroupCache.Flush()
	env.InstanceProfileCache.Flush()
	env.SSMCache.Flush()
	env.DiscoveredCapacityCache.Flush()
	env.CapacityReservationCache.Flush()
	env.PlacementGroupCache.Flush()
	env.ValidationCache.Flush()
	env.RecreationCache.Flush()
	env.ProtectedProfilesCache.Flush()
	env.RootVolumeTaskCache.Flush()
	env.RootVolumeSnapshotCache.Flush()
	mfs, err := crmetrics.Registry.Gather()
	if err != nil {
		for _, mf := range mfs {
			for _, metric := range mf.GetMetric() {
				if metric != nil {
					metric.Reset()
				}
			}
		}
	}
	env.LaunchTemplateProvider.CABundle = lo.ToPtr("Y2EtYnVuZGxlCg==")
	env.LaunchTemplateProvider.ClusterCIDR.Store(lo.ToPtr("10.100.0.0/16"))
	env.LaunchTemplateProvider.KubeDNSIP = net.ParseIP("10.0.100.10")
	env.LaunchTemplateProvider.ClusterEndpoint = "https://test-cluster"
}

func NodeInstanceIDFieldIndexer(ctx context.Context) func(ctrlcache.Cache) error {
	return func(c ctrlcache.Cache) error {
		return c.IndexField(ctx, &corev1.Node{}, "spec.instanceID", func(obj client.Object) []string {
			if obj.(*corev1.Node).Spec.ProviderID == "" {
				return nil
			}
			id, e := utils.ParseInstanceID(obj.(*corev1.Node).Spec.ProviderID)
			if e != nil || id == "" {
				return nil
			}
			return []string{id}
		})
	}
}

func NodeClaimInstanceIDFieldIndexer(ctx context.Context) func(ctrlcache.Cache) error {
	return func(c ctrlcache.Cache) error {
		return c.IndexField(ctx, &karpv1.NodeClaim{}, "status.instanceID", func(obj client.Object) []string {
			if obj.(*karpv1.NodeClaim).Status.ProviderID == "" {
				return nil
			}
			id, e := utils.ParseInstanceID(obj.(*karpv1.NodeClaim).Status.ProviderID)
			if e != nil || id == "" {
				return nil
			}
			return []string{id}
		})
	}
}
