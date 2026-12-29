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

package launchtemplate

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/awslabs/operatorpkg/option"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"go.uber.org/multierr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/placementgroup"
	"github.com/aws/karpenter-provider-aws/pkg/providers/securitygroup"
	"github.com/aws/karpenter-provider-aws/pkg/providers/subnet"
	"github.com/aws/karpenter-provider-aws/pkg/utils"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
)

const (
	// garbageCollectionInterval is how often the leader deletes untracked launch templates
	garbageCollectionInterval = 10 * time.Minute
	// garbageCollectionGracePeriod delays the first pass after election and spares templates younger than it
	garbageCollectionGracePeriod = 5 * time.Minute
)

type DefaultProviderOpts = option.Function[defaultProviderOpts]

type defaultProviderOpts struct {
	launchModeProvider LaunchModeProvider
	clock              clock.Clock
}

func WithLaunchModeProvider(provider LaunchModeProvider) DefaultProviderOpts {
	return func(opts *defaultProviderOpts) {
		opts.launchModeProvider = provider
	}
}

func WithClock(clk clock.Clock) DefaultProviderOpts {
	return func(opts *defaultProviderOpts) {
		opts.clock = clk
	}
}

type DefaultProvider struct {
	sync.Mutex
	LaunchModeProvider
	ec2api                 sdk.EC2API
	eksapi                 sdk.EKSAPI
	amiFamily              amifamily.Resolver
	securityGroupProvider  securitygroup.Provider
	subnetProvider         subnet.Provider
	placementGroupProvider placementgroup.Provider
	cache                  *cache.Cache
	clk                    clock.Clock
	KubeDNSIP              net.IP
	CABundle               *string
	ClusterEndpoint        string
	ClusterCIDR            atomic.Pointer[string]
	ClusterIPFamily        corev1.IPFamily
}

func NewDefaultProvider(
	ctx context.Context,
	cache *cache.Cache,
	ec2api sdk.EC2API,
	eksapi sdk.EKSAPI,
	amiFamily amifamily.Resolver,
	securityGroupProvider securitygroup.Provider,
	subnetProvider subnet.Provider,
	placementGroupProvider placementgroup.Provider,
	caBundle *string,
	startAsync <-chan struct{},
	kubeDNSIP net.IP,
	clusterEndpoint string,
	opts ...DefaultProviderOpts,
) *DefaultProvider {
	resolvedOpts := option.Resolve(opts...)
	if resolvedOpts.launchModeProvider == nil {
		resolvedOpts.launchModeProvider = defaultLaunchModeProvider{}
	}
	if resolvedOpts.clock == nil {
		resolvedOpts.clock = clock.RealClock{}
	}
	l := &DefaultProvider{
		LaunchModeProvider:     resolvedOpts.launchModeProvider,
		clk:                    resolvedOpts.clock,
		ec2api:                 ec2api,
		eksapi:                 eksapi,
		amiFamily:              amiFamily,
		securityGroupProvider:  securityGroupProvider,
		subnetProvider:         subnetProvider,
		placementGroupProvider: placementGroupProvider,
		cache:                  cache,
		CABundle:               caBundle,
		KubeDNSIP:              kubeDNSIP,
		ClusterEndpoint:        clusterEndpoint,
		ClusterIPFamily:        lo.Ternary(kubeDNSIP != nil && kubeDNSIP.To4() == nil, corev1.IPv6Protocol, corev1.IPv4Protocol),
	}
	l.cache.OnEvicted(l.cachedEvictedFunc(ctx))
	go func() {
		// only garbage collect once elected leader
		select {
		case <-startAsync:
		case <-ctx.Done():
			return
		}
		for delay := garbageCollectionGracePeriod; ; delay = garbageCollectionInterval {
			select {
			case <-l.clk.After(delay):
			case <-ctx.Done():
				return
			}
			l.deleteUnownedLaunchTemplates(ctx)
		}
	}()
	return l
}

func (p *DefaultProvider) EnsureAll(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	nodeClaim *karpv1.NodeClaim,
	instanceTypes []*cloudprovider.InstanceType,
	capacityType string,
	tags map[string]string,
	tenancyType string,
) ([]*LaunchTemplate, error) {
	p.Lock()
	defer p.Unlock()

	opts, err := p.CreateAMIOptions(ctx, nodeClass, lo.Assign(
		nodeClaim.Labels,
		map[string]string{karpv1.CapacityTypeLabelKey: capacityType},
	), tags)
	if err != nil {
		return nil, err
	}

	var pgID string
	var pgPartition int32
	if pg, _ := p.placementGroupProvider.Get(ctx, nodeClass); pg != nil {
		pgID = pg.ID
		if pg.Strategy == placementgroup.StrategyPartition {
			reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
			// Pick the lowest partition deterministically. EC2 only accepts one partition number.
			// If this partition ICEs, the offering is marked unavailable and the provisioner
			// generates a new NodeClaim with the remaining partitions.
			if partitionReq := reqs.Get(v1.LabelPlacementGroupPartition); partitionReq != nil {
				if values := partitionReq.Values(); len(values) > 0 {
					sort.Strings(values)
					if parsed, err := strconv.ParseInt(values[0], 10, 32); err == nil {
						pgPartition = int32(parsed)
					}
				}
			}
		}
	}
	resolvedLaunchTemplates, err := p.amiFamily.Resolve(ctx, nodeClass, nodeClaim, instanceTypes, capacityType, tenancyType, opts, pgID, pgPartition)
	if err != nil {
		return nil, err
	}
	var launchTemplates []*LaunchTemplate
	for _, resolvedLaunchTemplate := range resolvedLaunchTemplates {
		// Ensure the launch template exists, or create it
		ec2LaunchTemplate, err := p.ensureLaunchTemplate(ctx, resolvedLaunchTemplate)
		if err != nil {
			return nil, err
		}
		// Karpenter never adds versions, so the latest is the one it created
		launchTemplates = append(launchTemplates, &LaunchTemplate{
			Name:                  aws.ToString(ec2LaunchTemplate.LaunchTemplateName),
			ID:                    aws.ToString(ec2LaunchTemplate.LaunchTemplateId),
			Version:               strconv.FormatInt(lo.FromPtrOr(ec2LaunchTemplate.LatestVersionNumber, 1), 10),
			InstanceTypes:         resolvedLaunchTemplate.InstanceTypes,
			ImageID:               resolvedLaunchTemplate.AMIID,
			CapacityReservationID: resolvedLaunchTemplate.CapacityReservationID,
			Zone:                  resolvedLaunchTemplate.Zone,
		})
	}
	return launchTemplates, nil
}

// InvalidateCache drops the template from the cache without deleting it, since other launches may still use it
func (p *DefaultProvider) InvalidateCache(ctx context.Context, ltName string, ltID string) {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("launch-template-name", ltName, "launch-template-id", ltID))
	p.Lock()
	defer p.Unlock()
	for key, id := range p.cachedLaunchTemplateIDs() {
		if id == ltID {
			log.FromContext(ctx).V(1).Info("invalidating launch template in the cache after a launch reported a template missing")
			// Swap in a marker so the eviction callback doesn't delete the template
			p.cache.Set(key, invalidated{}, cache.DefaultExpiration)
			p.cache.Delete(key)
		}
	}
}

// invalidated marks a cache entry whose template eviction must not delete
type invalidated struct{}

// cachedLaunchTemplateIDs maps each cache key to its template ID. Callers must hold the lock.
func (p *DefaultProvider) cachedLaunchTemplateIDs() map[string]string {
	ids := map[string]string{}
	for key, item := range p.cache.Items() {
		if lt, ok := item.Object.(ec2types.LaunchTemplate); ok {
			ids[key] = aws.ToString(lt.LaunchTemplateId)
		}
	}
	return ids
}

// LaunchTemplateName returns the cache key for the options, which also prefixes the template's EC2 name
func LaunchTemplateName(options *amifamily.LaunchTemplate) string {
	return fmt.Sprintf("%s/%d", v1.LaunchTemplateNamePrefix, lo.Must(hashstructure.Hash(options, hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})))
}

// uniqueLaunchTemplateName adds a random suffix so no one can claim the name first
func uniqueLaunchTemplateName(options *amifamily.LaunchTemplate) string {
	return fmt.Sprintf("%s-%s", LaunchTemplateName(options), strings.ToLower(rand.Text()))
}

func (p *DefaultProvider) CreateAMIOptions(ctx context.Context, nodeClass *v1.EC2NodeClass, labels, tags map[string]string) (*amifamily.Options, error) {
	labels = InjectDoNotSyncTaintsLabel(nodeClass.AMIFamily(), labels)
	// Relying on the status rather than an API call means that Karpenter is subject to a race
	// condition where EC2NodeClass spec changes haven't propagated to the status once a node
	// has launched.
	// If a user changes their EC2NodeClass and shortly after Karpenter launches a node,
	// in the worst case, the node could be drifted and re-created.
	// TODO @aengeda: add status generation fields to gate node creation until the status is updated from a spec change
	// Get constrained security groups
	if len(nodeClass.Status.SecurityGroups) == 0 {
		return nil, fmt.Errorf("no security groups are present in the status")
	}
	return &amifamily.Options{
		ClusterName:              options.FromContext(ctx).ClusterName,
		ClusterEndpoint:          p.ClusterEndpoint,
		ClusterCIDR:              p.ClusterCIDR.Load(),
		InstanceProfile:          nodeClass.Status.InstanceProfile,
		InstanceStorePolicy:      nodeClass.Spec.InstanceStorePolicy,
		AMISelectorTerms:         nodeClass.Spec.AMISelectorTerms,
		AMIs:                     nodeClass.Status.AMIs,
		SecurityGroups:           nodeClass.Status.SecurityGroups,
		Tags:                     tags,
		Labels:                   labels,
		CABundle:                 p.CABundle,
		KubeDNSIP:                p.KubeDNSIP,
		AssociatePublicIPAddress: nodeClass.Spec.AssociatePublicIPAddress,
		IPPrefixCount:            nodeClass.Spec.IPPrefixCount,
		NodeClassName:            nodeClass.Name,
	}, nil
}

// ensureLaunchTemplate returns a template this controller created, never an existing one. Callers must hold the lock.
func (p *DefaultProvider) ensureLaunchTemplate(ctx context.Context, options *amifamily.LaunchTemplate) (ec2types.LaunchTemplate, error) {
	key := LaunchTemplateName(options)
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("launch-template-key", key))
	// Replace fails if the entry expired after Get, so a template mid-eviction isn't returned
	if launchTemplate, ok := p.cache.Get(key); ok && p.cache.Replace(key, launchTemplate, cache.DefaultExpiration) == nil {
		return launchTemplate.(ec2types.LaunchTemplate), nil
	}
	// Evict an expired, unswept entry so its template is deleted, not overwritten
	p.cache.Delete(key)
	launchTemplate, err := p.createLaunchTemplate(ctx, options)
	if err != nil {
		return ec2types.LaunchTemplate{}, fmt.Errorf("creating launch template, %w", err)
	}
	p.cache.SetDefault(key, launchTemplate)
	return launchTemplate, nil
}

func (p *DefaultProvider) createLaunchTemplate(ctx context.Context, options *amifamily.LaunchTemplate) (ec2types.LaunchTemplate, error) {
	userData, err := options.UserData.Script(ctx)
	if err != nil {
		return ec2types.LaunchTemplate{}, err
	}
	// EC2 enforces its limit against the decoded bytes, so measure those rather than the base64 string.
	if raw, err := base64.StdEncoding.DecodeString(userData); err == nil {
		UserDataBytes.Set(float64(len(raw)), map[string]string{nodeClassLabel: options.NodeClassName})
		if len(raw) >= userDataWarnBytes {
			log.FromContext(ctx).Info("rendered user data is approaching the EC2 user data size limit",
				"userdata-bytes", len(raw), "warn-threshold", userDataWarnBytes, "limit", userDataMaxBytes)
		}
	}
	createLaunchTemplateInput, err := NewCreateLaunchTemplateInputBuilder(options, p.ClusterIPFamily, userData).WithLaunchModeProvider(p).Build(ctx)
	if err != nil {
		return ec2types.LaunchTemplate{}, err
	}
	output, err := p.ec2api.CreateLaunchTemplate(ctx, createLaunchTemplateInput)
	if err != nil {
		return ec2types.LaunchTemplate{}, err
	}
	log.FromContext(ctx).WithValues(
		"id", aws.ToString(output.LaunchTemplate.LaunchTemplateId),
		"name", aws.ToString(output.LaunchTemplate.LaunchTemplateName),
	).V(1).Info("created launch template")
	return lo.FromPtr(output.LaunchTemplate), nil
}

// generateNetworkInterfaces generates network interfaces for the launch template.
func generateNetworkInterfaces(options *amifamily.LaunchTemplate, clusterIPFamily corev1.IPFamily) []ec2types.LaunchTemplateInstanceNetworkInterfaceSpecificationRequest {
	connTrackSpec := connectionTrackingSpec(options.ConnectionTracking)
	if len(options.NetworkInterfaces) > 0 {
		return lo.Map(options.NetworkInterfaces, func(ni *amifamily.ResolvedNetworkInterface, _ int) ec2types.LaunchTemplateInstanceNetworkInterfaceSpecificationRequest {
			// Assigning IPPrefixCounts or AssociatePublicIpAddress to EFA-only ENIs results in RunInstances failures w/ InvalidParameterValue
			typeNotEFAOnly := ni.InterfaceType != v1.InterfaceType(ec2types.NetworkInterfaceTypeEfaOnly)
			var ipv4PrefixCount, ipv6PrefixCount, secondaryPrivateIPCount, ipv6AddressCount *int32
			if typeNotEFAOnly {
				ipv4PrefixCount, ipv6PrefixCount, secondaryPrivateIPCount, ipv6AddressCount = ipCounts(options, ni, clusterIPFamily)
			}

			groups := lo.Map(options.SecurityGroups, func(s v1.SecurityGroup, _ int) string { return s.ID })
			if len(ni.SecondaryENISecurityGroups) > 0 && (ni.NetworkCardIndex != 0 || ni.DeviceIndex != 0) {
				groups = lo.Map(ni.SecondaryENISecurityGroups, func(s v1.SecurityGroup, _ int) string { return s.ID })
			}
			return ec2types.LaunchTemplateInstanceNetworkInterfaceSpecificationRequest{
				NetworkCardIndex:               lo.ToPtr(ni.NetworkCardIndex),
				DeviceIndex:                    lo.ToPtr(ni.DeviceIndex),
				InterfaceType:                  lo.ToPtr(string(ni.InterfaceType)),
				SubnetId:                       lo.Ternary(ni.SubnetID != "", lo.ToPtr(ni.SubnetID), nil),
				Ipv4PrefixCount:                ipv4PrefixCount,
				Ipv6PrefixCount:                ipv6PrefixCount,
				SecondaryPrivateIpAddressCount: secondaryPrivateIPCount,
				Groups:                         groups,
				// Instances launched with multiple pre-configured network interfaces cannot set AssociatePublicIPAddress to true. This is an EC2 limitation. However, this does not apply for instances
				// with a single ENA network interface, and we should support those use cases. Launch failures with multiple enis as ENA should be considered user misconfiguration.
				AssociatePublicIpAddress:        lo.Ternary(typeNotEFAOnly, options.AssociatePublicIPAddress, nil),
				PrimaryIpv6:                     lo.Ternary(clusterIPFamily == corev1.IPv6Protocol && typeNotEFAOnly, lo.ToPtr(true), nil),
				Ipv6AddressCount:                ipv6AddressCount,
				ConnectionTrackingSpecification: lo.Ternary(typeNotEFAOnly, connTrackSpec, nil),
			}
		})
	}

	if options.EFACount != 0 {
		return lo.Times(options.EFACount, func(i int) ec2types.LaunchTemplateInstanceNetworkInterfaceSpecificationRequest {
			return ec2types.LaunchTemplateInstanceNetworkInterfaceSpecificationRequest{
				//nolint: gosec
				NetworkCardIndex: lo.ToPtr(int32(i)),
				// Some networking magic to ensure that one network card has higher priority than all the others (important if an instance needs a public IP w/o adding an EIP to every network card)
				DeviceIndex:     lo.ToPtr(lo.Ternary[int32](i == 0, 0, 1)),
				InterfaceType:   lo.ToPtr(string(ec2types.NetworkInterfaceTypeEfa)),
				Ipv4PrefixCount: lo.Ternary(clusterIPFamily == corev1.IPv6Protocol, nil, options.IPPrefixCount),
				Ipv6PrefixCount: lo.Ternary(clusterIPFamily == corev1.IPv6Protocol, options.IPPrefixCount, nil),
				Groups:          lo.Map(options.SecurityGroups, func(s v1.SecurityGroup, _ int) string { return s.ID }),
				// Instances launched with multiple pre-configured network interfaces cannot set AssociatePublicIPAddress to true. This is an EC2 limitation. However, this does not apply for instances
				// with a single EFA network interface, and we should support those use cases. Launch failures with multiple enis should be considered user misconfiguration.
				AssociatePublicIpAddress:        options.AssociatePublicIPAddress,
				PrimaryIpv6:                     lo.Ternary(clusterIPFamily == corev1.IPv6Protocol, lo.ToPtr(true), nil),
				Ipv6AddressCount:                lo.Ternary(clusterIPFamily == corev1.IPv6Protocol, lo.ToPtr(int32(1)), nil),
				ConnectionTrackingSpecification: connTrackSpec,
			}
		})
	}

	return []ec2types.LaunchTemplateInstanceNetworkInterfaceSpecificationRequest{
		{
			AssociatePublicIpAddress: options.AssociatePublicIPAddress,
			DeviceIndex:              aws.Int32(0),
			Ipv4PrefixCount:          lo.Ternary(clusterIPFamily == corev1.IPv6Protocol, nil, options.IPPrefixCount),
			Ipv6PrefixCount:          lo.Ternary(clusterIPFamily == corev1.IPv6Protocol, options.IPPrefixCount, nil),
			Groups: lo.Map(options.SecurityGroups, func(s v1.SecurityGroup, _ int) string {
				return s.ID
			}),
			PrimaryIpv6:                     lo.Ternary(clusterIPFamily == corev1.IPv6Protocol, lo.ToPtr(true), nil),
			Ipv6AddressCount:                lo.Ternary(clusterIPFamily == corev1.IPv6Protocol, lo.ToPtr(int32(1)), nil),
			ConnectionTrackingSpecification: connTrackSpec,
		},
	}
}

func ipCounts(options *amifamily.LaunchTemplate, ni *amifamily.ResolvedNetworkInterface, clusterIPFamily corev1.IPFamily) (
	ipv4PrefixCount *int32, ipv6PrefixCount *int32, secondaryPrivateIPCount *int32, ipv6AddressCount *int32,
) {
	if clusterIPFamily == corev1.IPv4Protocol {
		ipv4PrefixCount = lo.Ternary(ni.SecondaryIPPrefixCount != nil, ni.SecondaryIPPrefixCount, options.IPPrefixCount)
		secondaryPrivateIPCount = ni.SecondaryIPCount
	}
	if clusterIPFamily == corev1.IPv6Protocol {
		ipv6PrefixCount = lo.Ternary(ni.SecondaryIPPrefixCount != nil, ni.SecondaryIPPrefixCount, options.IPPrefixCount)
		// only one of ipv6PrefixCount and ipv6AddressCount can be set, otherwise we will see InvalidParamter exceptions
		ipv6AddressCount = lo.Ternary(ipv6PrefixCount != nil, nil, lo.ToPtr(int32(1)))
	}
	return ipv4PrefixCount, ipv6PrefixCount, secondaryPrivateIPCount, ipv6AddressCount
}

func connectionTrackingSpec(ct *v1.ConnectionTracking) *ec2types.ConnectionTrackingSpecificationRequest {
	if ct == nil || (ct.TCPEstablishedTimeout == nil && ct.UDPStreamTimeout == nil && ct.UDPTimeout == nil) {
		return nil
	}
	return &ec2types.ConnectionTrackingSpecificationRequest{
		TcpEstablishedTimeout: ct.TCPEstablishedTimeout,
		UdpStreamTimeout:      ct.UDPStreamTimeout,
		UdpTimeout:            ct.UDPTimeout,
	}
}

func blockDeviceMappings(blockDeviceMappings []*v1.BlockDeviceMapping) ([]ec2types.LaunchTemplateBlockDeviceMappingRequest, error) {
	if len(blockDeviceMappings) == 0 {
		// The EC2 API fails with empty slices and expects nil.
		return nil, nil
	}
	var blockDeviceMappingsRequest []ec2types.LaunchTemplateBlockDeviceMappingRequest
	for i, blockDeviceMapping := range blockDeviceMappings {
		if blockDeviceMapping == nil || lo.FromPtr(blockDeviceMapping.DeviceName) == "" || blockDeviceMapping.EBS == nil {
			return nil, fmt.Errorf("blockDeviceMappings[%d] must set both deviceName and ebs", i)
		}
		blockDeviceMappingsRequest = append(blockDeviceMappingsRequest, ec2types.LaunchTemplateBlockDeviceMappingRequest{
			DeviceName: blockDeviceMapping.DeviceName,
			Ebs: &ec2types.LaunchTemplateEbsBlockDeviceRequest{
				DeleteOnTermination: blockDeviceMapping.EBS.DeleteOnTermination,
				Encrypted:           blockDeviceMapping.EBS.Encrypted,
				VolumeType:          ec2types.VolumeType(aws.ToString(blockDeviceMapping.EBS.VolumeType)),
				//Lints here can be removed when we update options.EBS.IOPS and Throughput type to be int32
				//nolint: gosec
				Iops: lo.EmptyableToPtr(int32(lo.FromPtr(blockDeviceMapping.EBS.IOPS))),
				//nolint: gosec
				Throughput:               lo.EmptyableToPtr(int32(lo.FromPtr(blockDeviceMapping.EBS.Throughput))),
				KmsKeyId:                 blockDeviceMapping.EBS.KMSKeyID,
				SnapshotId:               blockDeviceMapping.EBS.SnapshotID,
				VolumeInitializationRate: blockDeviceMapping.EBS.VolumeInitializationRate,
				VolumeSize:               volumeSize(blockDeviceMapping.EBS.VolumeSize),
			},
		})
	}
	return blockDeviceMappingsRequest, nil
}

// volumeSize returns a GiB scaled value from a resource quantity or nil if the resource quantity passed in is nil
func volumeSize(volumeSize *string) *int32 {
	if volumeSize == nil {
		return nil
	}
	quantity := resource.MustParse(*volumeSize)
	// Converts the value to Gi and rounds up the value to the nearest Gi
	return lo.ToPtr(int32(math.Ceil(quantity.AsApproximateFloat64() / math.Pow(2, 30))))
}

func cpuOptions(cpuOptions *v1.CPUOptions) *ec2types.LaunchTemplateCpuOptionsRequest {
	if cpuOptions == nil || cpuOptions.NestedVirtualization == nil {
		return nil
	}
	return &ec2types.LaunchTemplateCpuOptionsRequest{
		NestedVirtualization: ec2types.NestedVirtualizationSpecification(*cpuOptions.NestedVirtualization),
	}
}

// deleteUnownedLaunchTemplates deletes this cluster's untracked Karpenter templates older than the grace period
func (p *DefaultProvider) deleteUnownedLaunchTemplates(ctx context.Context) {
	clusterName := options.FromContext(ctx).ClusterName
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("tag-key", v1.EKSClusterNameTagKey, "tag-value", clusterName))

	createdBefore := p.clk.Now().Add(-garbageCollectionGracePeriod)
	listed, err := p.listLaunchTemplates(ctx, clusterName)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed listing launch templates for garbage collection")
		return
	}
	launchTemplates := lo.Filter(listed, func(lt ec2types.LaunchTemplate, _ int) bool {
		tags := lo.SliceToMap(lt.Tags, func(t ec2types.Tag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })
		_, hasNodePool := tags[v1.NodePoolTagKey]
		return strings.HasPrefix(aws.ToString(lt.LaunchTemplateName), v1.LaunchTemplateNamePrefix+"/") &&
			tags[fmt.Sprintf("kubernetes.io/cluster/%s", clusterName)] == "owned" && hasNodePool &&
			lt.CreateTime != nil && lt.CreateTime.Before(createdBefore)
	})
	// Snapshot after listing, so every listed template this controller created is in it
	p.Lock()
	cached := sets.New(lo.Values(p.cachedLaunchTemplateIDs())...)
	p.Unlock()

	deleted := 0
	for _, lt := range launchTemplates {
		if ctx.Err() != nil {
			return
		}
		if !cached.Has(aws.ToString(lt.LaunchTemplateId)) && p.deleteLaunchTemplate(ctx, lt) {
			deleted++
		}
	}
	if deleted > 0 {
		log.FromContext(ctx).WithValues("count", deleted).V(1).Info("garbage collected launch templates")
	}
}

// listLaunchTemplates returns every launch template tagged for the cluster
func (p *DefaultProvider) listLaunchTemplates(ctx context.Context, clusterName string) ([]ec2types.LaunchTemplate, error) {
	paginator := ec2.NewDescribeLaunchTemplatesPaginator(p.ec2api, &ec2.DescribeLaunchTemplatesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String(fmt.Sprintf("tag:%s", v1.EKSClusterNameTagKey)),
				Values: []string{clusterName},
			},
		},
		// MaxResults for DescribeLaunchTemplates is capped at 200
		MaxResults: lo.ToPtr[int32](200),
	})
	var launchTemplates []ec2types.LaunchTemplate
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		launchTemplates = append(launchTemplates, page.LaunchTemplates...)
	}
	return launchTemplates, nil
}

// cachedEvictedFunc deletes each evicted template. It doesn't lock, since the cache also evicts under the lock.
func (p *DefaultProvider) cachedEvictedFunc(ctx context.Context) func(string, any) {
	return func(_ string, v any) {
		if lt, ok := v.(ec2types.LaunchTemplate); ok {
			p.deleteLaunchTemplate(ctx, lt)
		}
	}
}

// deleteLaunchTemplate deletes the template by ID and reports whether it did
func (p *DefaultProvider) deleteLaunchTemplate(ctx context.Context, lt ec2types.LaunchTemplate) bool {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("id", aws.ToString(lt.LaunchTemplateId), "name", aws.ToString(lt.LaunchTemplateName)))
	if _, err := p.ec2api.DeleteLaunchTemplate(ctx, &ec2.DeleteLaunchTemplateInput{LaunchTemplateId: lt.LaunchTemplateId}); err != nil {
		if !awserrors.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "failed to delete launch template")
		}
		return false
	}
	log.FromContext(ctx).V(1).Info("deleted launch template")
	return true
}

func (p *DefaultProvider) DeleteAll(ctx context.Context, nodeClass *v1.EC2NodeClass) error {
	clusterName := options.FromContext(ctx).ClusterName
	var ltNames []*string

	paginator := ec2.NewDescribeLaunchTemplatesPaginator(p.ec2api, &ec2.DescribeLaunchTemplatesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String(fmt.Sprintf("tag:%s", v1.EKSClusterNameTagKey)),
				Values: []string{clusterName},
			},
			{
				Name:   aws.String(fmt.Sprintf("tag:%s", v1.NodeClassTagKey)),
				Values: []string{nodeClass.Name},
			},
		},
		// MaxResults for DescribeLaunchTemplates is capped at 200
		MaxResults: lo.ToPtr[int32](200),
	})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("fetching launch templates, %w", err)
		}

		for _, lt := range page.LaunchTemplates {
			ltNames = append(ltNames, lt.LaunchTemplateName)
		}
	}

	var deleteErr error
	for _, name := range ltNames {
		_, err := p.ec2api.DeleteLaunchTemplate(ctx, &ec2.DeleteLaunchTemplateInput{LaunchTemplateName: name})
		// Eviction or garbage collection may have deleted it already
		deleteErr = multierr.Append(deleteErr, awserrors.IgnoreNotFound(err))
	}
	if len(ltNames) > 0 {
		log.FromContext(ctx).WithValues("launchTemplates", utils.PrettySlice(lo.FromSlicePtr(ltNames), 5)).V(1).Info("deleted launch templates")
	}
	UserDataBytes.Delete(map[string]string{nodeClassLabel: nodeClass.Name})
	if deleteErr != nil {
		return fmt.Errorf("deleting launch templates, %w", deleteErr)
	}
	return nil
}
func (p *DefaultProvider) ResolveClusterCIDR(ctx context.Context) error {
	if p.ClusterCIDR.Load() != nil {
		return nil
	}
	out, err := p.eksapi.DescribeCluster(ctx, &eks.DescribeClusterInput{
		Name: aws.String(options.FromContext(ctx).ClusterName),
	})
	if err != nil {
		return err
	}
	if ipv4CIDR := out.Cluster.KubernetesNetworkConfig.ServiceIpv4Cidr; ipv4CIDR != nil {
		p.ClusterCIDR.Store(ipv4CIDR)
		log.FromContext(ctx).WithValues("cluster-cidr", *ipv4CIDR).V(1).Info("discovered cluster CIDR")
		return nil
	}
	if ipv6CIDR := out.Cluster.KubernetesNetworkConfig.ServiceIpv6Cidr; ipv6CIDR != nil {
		p.ClusterCIDR.Store(ipv6CIDR)
		log.FromContext(ctx).WithValues("cluster-cidr", *ipv6CIDR).V(1).Info("discovered cluster CIDR")
		return nil
	}
	return fmt.Errorf("no CIDR found in DescribeCluster response")
}

// InjectDoNotSyncTaintsLabel adds a label for all non-custom AMI families. It is exported just for ease
// of testing.
// This label is to tell karpenter that it should *not* sync taints. This is to work around a race condition.
// By default, this label is not added to the custom AMI family as users may still want their taints synced. Startup
// taints will be racy for custom AMIs if they do not add this label, however.
// https://github.com/kubernetes-sigs/karpenter/issues/1772
func InjectDoNotSyncTaintsLabel(amiFamilyName string, labels map[string]string) map[string]string {
	if amiFamilyName != v1.AMIFamilyCustom {
		return lo.Assign(labels, map[string]string{karpv1.NodeDoNotSyncTaintsLabelKey: "true"})
	}
	return labels
}
