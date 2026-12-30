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
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	kubeletcel "github.com/aws/karpenter-provider-aws/pkg/cel"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

const (
	MemoryAvailable = "memory.available"
	NodeFSAvailable = "nodefs.available"
)

var (
	instanceTypeScheme = regexp.MustCompile(`(^[a-z]+)(\-[0-9]+tb)?([0-9]+).*\.`)
)

type ZoneData struct {
	Name      string
	ID        string
	Available bool
}

type Resolver interface {
	// CacheKey tells the InstanceType cache if something changes about the InstanceTypes or Offerings based on the NodeClass.
	CacheKey(NodeClass) string
	// Resolve generates an InstanceType based on raw InstanceTypeInfo and NodeClass setting data.
	//
	// An error means resolution failed and is fatal to the whole listing - e.g. a kubelet CEL expression that
	// can't be evaluated - since it usually means the NodeClass is misconfigured rather than that one instance
	// type is unusable. To decline to offer an instance type without failing the listing, return a nil
	// InstanceType and a nil error; List skips it and Get reports a failed lookup.
	Resolve(ctx context.Context, info ec2types.InstanceTypeInfo, zones []string, nodeClass NodeClass, parsedKubelet *v1.ParsedKubeletConfig) (*cloudprovider.InstanceType, error)
}

type DefaultResolver struct {
	region string
	celEnv *kubeletcel.CELEnvironment
}

func NewDefaultResolver(region string, celEnv *kubeletcel.CELEnvironment) *DefaultResolver {
	return &DefaultResolver{
		region: region,
		celEnv: celEnv,
	}
}

func (d *DefaultResolver) CacheKey(nodeClass NodeClass) string {
	kc := nodeClass.KubeletConfiguration()
	kcHash, _ := hashstructure.Hash(kc.String(), hashstructure.FormatV2, nil)
	blockDeviceMappingsHash, _ := hashstructure.Hash(nodeClass.BlockDeviceMappings(), hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	capacityReservationHash, _ := hashstructure.Hash(nodeClass.CapacityReservations(), hashstructure.FormatV2, nil)
	networkInterfaceHash, _ := hashstructure.Hash(nodeClass.NetworkInterfaces(), hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	return fmt.Sprintf(
		"%016x-%016x-%016x-%016x-%s-%s",
		kcHash,
		blockDeviceMappingsHash,
		capacityReservationHash,
		networkInterfaceHash,
		lo.FromPtr((*string)(nodeClass.InstanceStorePolicy())),
		nodeClass.AMIFamily(),
	)
}

func (d *DefaultResolver) Resolve(ctx context.Context, info ec2types.InstanceTypeInfo, zones []string, nodeClass NodeClass, parsed *v1.ParsedKubeletConfig) (*cloudprovider.InstanceType, error) {
	// !!! Important !!!
	// Any changes to the values passed into the NewInstanceType method will require making updates to the cache key
	// so that Karpenter is able to cache the set of InstanceTypes based on values that alter the set of instance types
	// !!! Important !!!
	// parsed is the NodeClass' kubelet config, unmarshaled once by the caller and shared across every instance
	// type. The provider's callers never pass nil -- a config that won't decode fails in parseKubeletConfig
	// before reaching here, so this is just for precaution.
	if parsed == nil {
		return nil, serrors.Wrap(
			fmt.Errorf("resolving instance type, kubelet configuration was not parsed"),
			"instance-type", info.InstanceType)
	}
	amiFamily := amifamily.GetAMIFamily(nodeClass.AMIFamily(), &amifamily.Options{})
	// maxPods is resolved first so that kubeReserved/systemReserved expressions see the resolved maxPods value
	// (per design: their max_pods reference is the resolved maxPods, whether from a static value, the maxPods
	// expression, or the default). Fields come from the parsed open map rather than a typed struct.
	maxPods, err := resolveMaxPods(ctx, d.celEnv, info, parsed.MaxPods, amiFamily, parsed.PodsPerCore, nodeClass.NetworkInterfaces())
	if err != nil {
		return nil, serrors.Wrap(
			fmt.Errorf("resolving maxPods, %w", err),
			"instance-type", info.InstanceType)
	}
	kubeReserved, err := resolveResourceExpressions(ctx, d.celEnv, info, parsed.KubeReserved, amiFamily, maxPods, parsed.PodsPerCore, nodeClass.NetworkInterfaces())
	if err != nil {
		return nil, serrors.Wrap(
			fmt.Errorf("resolving kubeReserved, %w", err),
			"instance-type", info.InstanceType)
	}
	systemReserved, err := resolveResourceExpressions(ctx, d.celEnv, info, parsed.SystemReserved, amiFamily, maxPods, parsed.PodsPerCore, nodeClass.NetworkInterfaces())
	if err != nil {
		return nil, serrors.Wrap(
			fmt.Errorf("resolving systemReserved, %w", err),
			"instance-type", info.InstanceType)
	}
	// volumeSize CEL expressions are resolved through the same shared path the launch template resolver uses, so the
	// ephemeral-storage capacity computed below matches the volume that's actually created.
	blockDeviceMappings, err := amifamily.ResolveBlockDeviceMappings(ctx, d.celEnv, nodeClass.BlockDeviceMappings(), func() (kubeletcel.InstanceTypeVars, error) {
		return buildCELVars(ctx, info, amiFamily, maxPods, parsed.PodsPerCore, nodeClass.NetworkInterfaces()), nil
	})
	if err != nil {
		return nil, serrors.Wrap(
			fmt.Errorf("resolving blockDeviceMappings, %w", err),
			"instance-type", info.InstanceType)
	}
	return NewInstanceType(
		ctx,
		info,
		d.region,
		zones,
		nodeClass.ZoneInfo(),
		blockDeviceMappings,
		nodeClass.InstanceStorePolicy(),
		nodeClass.NetworkInterfaces(),
		maxPods,
		parsed.PodsPerCore,
		kubeReserved,
		systemReserved,
		parsed.EvictionHard,
		parsed.EvictionSoft,
		nodeClass.AMIFamily(),
		lo.Filter(nodeClass.CapacityReservations(), func(cr v1.CapacityReservation, _ int) bool {
			return cr.InstanceType == string(info.InstanceType)
		}),
	), nil
}

// evaluateResourceExpressions validates the kubeReserved and systemReserved CEL expressions for the given
// instance type, returning an error for the first expression that fails to evaluate or produces a negative value.
func evaluateResourceExpressions(celEnv *kubeletcel.CELEnvironment, kc *v1.ParsedKubeletConfig, celVars kubeletcel.InstanceTypeVars, info ec2types.InstanceTypeInfo) error {
	for _, resourceExpressions := range []struct {
		field string
		m     map[string]string
	}{
		{"kubeReserved", kc.KubeReserved},
		{"systemReserved", kc.SystemReserved},
	} {
		for k, v := range resourceExpressions.m {
			// Values that parse as valid Kubernetes resource quantities are used as-is, not evaluated.
			if _, qErr := resource.ParseQuantity(v); qErr == nil {
				continue
			}
			result, err := celEnv.EvaluateExpression(v, celVars)
			if err != nil {
				return serrors.Wrap(
					fmt.Errorf("evaluating kubelet resource expression, %w", err),
					"instance-type", info.InstanceType,
					"field", resourceExpressions.field,
					"key", k,
					"expression", v,
				)
			}
			if result < 0 {
				return serrors.Wrap(
					fmt.Errorf("kubelet resource expression evaluated to a negative value"),
					"instance-type", info.InstanceType,
					"field", resourceExpressions.field,
					"key", k,
					"expression", v,
					"result", result,
				)
			}
		}
	}
	return nil
}

// resolveMaxPods resolves the MaxPods IntOrString value to a concrete int32. If it's an integer, it's
// returned directly. If it's a string, it's evaluated as a CEL expression, returning an error if it fails
// to evaluate or falls outside the valid int32 range.
func resolveMaxPods(ctx context.Context, celEnv *kubeletcel.CELEnvironment, info ec2types.InstanceTypeInfo, maxPods *intstr.IntOrString, amiFamily amifamily.AMIFamily, podsPerCore *int32, networkInterfaces []*v1.NetworkInterface) (*int32, error) {
	// A nil maxPods leaves the AMI family default in place.
	if maxPods == nil {
		return nil, nil
	}
	// An int is already concrete, and the CRD rejects a negative one. intstr.IntOrString has no third type,
	// so an unrecognized Type is treated the same way rather than silently resolving to the default.
	if maxPods.Type != intstr.String {
		return &maxPods.IntVal, nil
	}
	// A string maxPods is a CEL expression, which is only honored when the NodeClassCEL gate is on. With the
	// gate off, fall back to the AMI family default (nil) rather than evaluating it, so a gate-off cluster
	// never launches nodes configured from an expression the user hasn't opted into. The validation controller
	// rejects such a NodeClass separately; this guards the resolution path itself.
	if !options.FromContext(ctx).FeatureGates.NodeClassCEL {
		return nil, nil
	}
	// The maxPods expression can't reference its own result, so max_pods exposes the default
	celVars := buildCELVars(ctx, info, amiFamily, nil, podsPerCore, networkInterfaces)
	result, err := celEnv.EvaluateExpression(maxPods.StrVal, celVars)
	if err != nil {
		return nil, serrors.Wrap(
			fmt.Errorf("evaluating maxPods expression, %w", err),
			"instance-type", info.InstanceType,
			"expression", maxPods.StrVal,
		)
	}
	if result < 0 || result > math.MaxInt32 {
		return nil, serrors.Wrap(
			fmt.Errorf("maxPods expression evaluated to a value outside the valid range [0, %d]", math.MaxInt32),
			"instance-type", info.InstanceType,
			"expression", maxPods.StrVal,
			"result", result,
		)
	}
	return lo.ToPtr(int32(result)), nil
}

// resolveResourceExpressions evaluates CEL expressions in a resource map (kubeReserved or systemReserved).
// Values that parse as valid Kubernetes resource quantities are left as-is.
// Values that fail to parse as quantities are evaluated as CEL expressions.
func resolveResourceExpressions(ctx context.Context, celEnv *kubeletcel.CELEnvironment, info ec2types.InstanceTypeInfo, resourceMap map[string]string, amiFamily amifamily.AMIFamily, maxPods, podsPerCore *int32, networkInterfaces []*v1.NetworkInterface) (map[string]string, error) {
	// With the NodeClassCEL gate off, expression-valued entries aren't honored: keep only the static quantity
	// entries and drop the expressions, so a gate-off cluster falls back to the AMI family defaults for them
	// rather than resolving an expression the user hasn't opted into. Mirrors the maxPods handling above.
	if !options.FromContext(ctx).FeatureGates.NodeClassCEL {
		return lo.PickBy(resourceMap, func(_ string, v string) bool {
			_, err := resource.ParseQuantity(v)
			return err == nil
		}), nil
	}
	return celEnv.ResolveResourceMap(ctx, resourceMap, func() (kubeletcel.InstanceTypeVars, error) {
		return buildCELVars(ctx, info, amiFamily, maxPods, podsPerCore, networkInterfaces), nil
	})
}

// extractENILimits pulls the default ENI count and IPv4-addresses-per-ENI from the live EC2
// network info (DescribeInstanceTypes). It is the single source of truth for these values so
// that CEL evaluation during scheduling (buildCELVars) and during launch template resolution
// (via the provider's ENILimits accessor) can never diverge.
func extractENILimits(info ec2types.InstanceTypeInfo) (defaultENIs, ipsPerENI int64) {
	if info.NetworkInfo != nil && info.NetworkInfo.NetworkCards != nil && info.NetworkInfo.DefaultNetworkCardIndex != nil {
		defaultENIs = int64(lo.FromPtr(info.NetworkInfo.NetworkCards[lo.FromPtr(info.NetworkInfo.DefaultNetworkCardIndex)].MaximumNetworkInterfaces))
	}
	if info.NetworkInfo != nil && info.NetworkInfo.Ipv4AddressesPerInterface != nil {
		ipsPerENI = int64(lo.FromPtr(info.NetworkInfo.Ipv4AddressesPerInterface))
	}
	return defaultENIs, ipsPerENI
}

// buildCELVars constructs the CEL variable bindings from EC2 instance type info.
func buildCELVars(ctx context.Context, info ec2types.InstanceTypeInfo, amiFamily amifamily.AMIFamily, maxPods, podsPerCore *int32, networkInterfaces []*v1.NetworkInterface) kubeletcel.InstanceTypeVars {
	defaultENIs, ipsPerENI := extractENILimits(info)
	maxPodsVal := pods(ctx, info, amiFamily, maxPods, podsPerCore, networkInterfaces).Value()
	return kubeletcel.InstanceTypeVars{
		VCPUs:        int64(lo.FromPtr(info.VCpuInfo.DefaultVCpus)),
		MemoryMiB:    lo.FromPtr(info.MemoryInfo.SizeInMiB),
		DefaultENIs:  defaultENIs,
		IPsPerENI:    ipsPerENI,
		MaxPods:      maxPodsVal,
		InstanceType: string(info.InstanceType),
	}
}

func NewInstanceType(
	ctx context.Context,
	info ec2types.InstanceTypeInfo,
	region string,
	offeringZones []string,
	subnetZoneInfo []v1.ZoneInfo,
	blockDeviceMappings []*v1.BlockDeviceMapping,
	instanceStorePolicy *v1.InstanceStorePolicy,
	networkInterfaces []*v1.NetworkInterface,
	maxPods *int32,
	podsPerCore *int32,
	kubeReserved map[string]string,
	systemReserved map[string]string,
	evictionHard map[string]string,
	evictionSoft map[string]string,
	amiFamilyType string,
	capacityReservations []v1.CapacityReservation,
) *cloudprovider.InstanceType {
	amiFamily := amifamily.GetAMIFamily(amiFamilyType, &amifamily.Options{})
	it := &cloudprovider.InstanceType{
		Name:         string(info.InstanceType),
		Requirements: computeRequirements(info, region, offeringZones, subnetZoneInfo, amiFamily, capacityReservations),
		Capacity:     computeCapacity(ctx, info, amiFamily, blockDeviceMappings, instanceStorePolicy, networkInterfaces, maxPods, podsPerCore),
		Overhead: &cloudprovider.InstanceTypeOverhead{
			KubeReserved: kubeReservedResources(cpu(info), lo.Ternary(amiFamily.FeatureFlags().UsesENILimitedMemoryOverhead,
				ENILimitedPods(ctx, info, 0, networkInterfaces), pods(ctx, info, amiFamily, maxPods, podsPerCore, networkInterfaces)), kubeReserved),
			SystemReserved:    systemReservedResources(systemReserved),
			EvictionThreshold: evictionThreshold(memory(ctx, info), ephemeralStorage(info, amiFamily, blockDeviceMappings, instanceStorePolicy), evictionHard),
		},
		VolumeAttachmentLimits: volumeAttachmentLimits(info),
	}
	if it.Requirements.Compatible(scheduling.NewRequirements(scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, string(corev1.Windows)))) == nil {
		it.Capacity[v1.ResourcePrivateIPv4Address] = *privateIPv4Address(string(info.InstanceType))
	}
	return it
}

//nolint:gocyclo
func computeRequirements(
	info ec2types.InstanceTypeInfo,
	region string,
	offeringZones []string,
	subnetZoneInfo []v1.ZoneInfo,
	amiFamily amifamily.AMIFamily,
	capacityReservations []v1.CapacityReservation,
) scheduling.Requirements {
	capacityTypes := lo.FilterMap(info.SupportedUsageClasses, func(uc ec2types.UsageClassType, _ int) (string, bool) {
		if uc != ec2types.UsageClassTypeOnDemand && uc != ec2types.UsageClassTypeSpot {
			return "", false
		}
		return string(uc), true
	})
	if lo.Contains(capacityTypes, karpv1.CapacityTypeOnDemand) {
		// Capacity types the cloud provider registered in the on-demand class are on-demand capacity bought another way,
		// so they're valid wherever on-demand is. An additional offering resolver supplies their offerings.
		capacityTypes = append(capacityTypes, lo.Without(cloudprovider.CapacityTypesOf(cloudprovider.CapacityTypeClassOnDemand), karpv1.CapacityTypeOnDemand)...)
	}
	if len(capacityReservations) != 0 {
		capacityTypes = append(capacityTypes, karpv1.CapacityTypeReserved)
	}

	// Available zones is the set intersection between zones where the instance type is available, and zones which are
	// available via the provided EC2NodeClass.
	availableZones := sets.New(offeringZones...).Intersection(sets.New(lo.Map(subnetZoneInfo, func(info v1.ZoneInfo, _ int) string {
		return info.Zone
	})...))
	requirements := scheduling.NewRequirements(
		// Well Known Upstream
		scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, string(info.InstanceType)),
		scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, getArchitecture(info)),
		scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, getOS(info, amiFamily)...),
		scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, availableZones.UnsortedList()...),
		scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, region),
		scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
		// Well Known to Karpenter
		scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, capacityTypes...),
		// Well Known to AWS
		scheduling.NewRequirement(v1.LabelInstanceCPU, corev1.NodeSelectorOpIn, fmt.Sprint(lo.FromPtr(info.VCpuInfo.DefaultVCpus))),
		scheduling.NewRequirement(v1.LabelInstanceCPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceCPUSustainedClockSpeedMhz, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceCPUBurstable, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceMemory, corev1.NodeSelectorOpIn, fmt.Sprint(lo.FromPtr(info.MemoryInfo.SizeInMiB))),
		scheduling.NewRequirement(v1.LabelInstanceEBSBandwidth, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceNetworkBandwidth, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceCategory, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceCapabilityFlex, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceFamily, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceGeneration, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceLocalNVME, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceSize, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceGPUName, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceGPUManufacturer, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceGPUCount, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceGPUMemory, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelNvidiaGPUPresent, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceAcceleratorName, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceAcceleratorManufacturer, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceAcceleratorCount, corev1.NodeSelectorOpDoesNotExist),
		scheduling.NewRequirement(v1.LabelInstanceHypervisor, corev1.NodeSelectorOpIn, string(info.Hypervisor)),
		scheduling.NewRequirement(v1.LabelInstanceEncryptionInTransitSupported, corev1.NodeSelectorOpIn, fmt.Sprint(aws.ToBool(info.NetworkInfo.EncryptionInTransitSupported))),
		scheduling.NewRequirement(v1.LabelInstanceTenancy, corev1.NodeSelectorOpIn, string(ec2types.TenancyDefault), string(ec2types.TenancyDedicated)),
	)

	// Only add zone-id label when available in offerings. It may not be available if a user has upgraded from a
	// previous version of Karpenter w/o zone-id support and the nodeclass subnet status has not yet updated.
	if zoneIDs := lo.FilterMap(subnetZoneInfo, func(info v1.ZoneInfo, _ int) (string, bool) {
		if !availableZones.Has(info.Zone) {
			return "", false
		}
		return info.ZoneID, true
	}); len(zoneIDs) != 0 {
		requirements.Add(scheduling.NewRequirement(v1.LabelTopologyZoneID, corev1.NodeSelectorOpIn, zoneIDs...))
	}
	if len(capacityReservations) != 0 {
		requirements.Add(scheduling.NewRequirement(cloudprovider.ReservationIDLabel, corev1.NodeSelectorOpIn, lo.Map(capacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return cr.ID
		})...))
		requirements.Add(scheduling.NewRequirement(v1.LabelCapacityReservationType, corev1.NodeSelectorOpIn, lo.Map(capacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return string(cr.ReservationType)
		})...))
		requirements.Add(scheduling.NewRequirement(v1.LabelCapacityReservationInterruptible, corev1.NodeSelectorOpIn, lo.Map(capacityReservations, func(cr v1.CapacityReservation, _ int) string {
			return fmt.Sprintf("%t", cr.Interruptible)
		})...))
	} else {
		requirements.Add(scheduling.NewRequirement(cloudprovider.ReservationIDLabel, corev1.NodeSelectorOpDoesNotExist))
		requirements.Add(scheduling.NewRequirement(v1.LabelCapacityReservationType, corev1.NodeSelectorOpDoesNotExist))
		requirements.Add(scheduling.NewRequirement(v1.LabelCapacityReservationInterruptible, corev1.NodeSelectorOpDoesNotExist))
	}
	// Instance Type Labels
	instanceFamilyParts := instanceTypeScheme.FindStringSubmatch(string(info.InstanceType))
	if len(instanceFamilyParts) == 4 {
		requirements[v1.LabelInstanceCategory].Insert(instanceFamilyParts[1])
		requirements[v1.LabelInstanceGeneration].Insert(instanceFamilyParts[3])
	}
	instanceTypeParts := strings.Split(string(info.InstanceType), ".")
	if len(instanceTypeParts) == 2 {
		requirements.Get(v1.LabelInstanceFamily).Insert(instanceTypeParts[0])
		requirements.Get(v1.LabelInstanceSize).Insert(instanceTypeParts[1])
	}
	if info.InstanceStorageInfo != nil && info.InstanceStorageInfo.NvmeSupport != ec2types.EphemeralNvmeSupportUnsupported && info.InstanceStorageInfo.TotalSizeInGB != nil {
		requirements[v1.LabelInstanceLocalNVME].Insert(fmt.Sprint(lo.FromPtr(info.InstanceStorageInfo.TotalSizeInGB)))
	}
	if strings.Contains(instanceTypeParts[0], "-flex") {
		requirements[v1.LabelInstanceCapabilityFlex].Insert("true")
	} else {
		requirements[v1.LabelInstanceCapabilityFlex].Insert("false")
	}

	// Network bandwidth
	if bandwidth, ok := InstanceTypeBandwidthMegabits[string(info.InstanceType)]; ok {
		requirements[v1.LabelInstanceNetworkBandwidth].Insert(fmt.Sprint(bandwidth))
	}
	// GPU Labels
	if info.GpuInfo != nil && len(info.GpuInfo.Gpus) == 1 {
		gpu := info.GpuInfo.Gpus[0]
		requirements.Get(v1.LabelInstanceGPUName).Insert(lowerKabobCase(aws.ToString(gpu.Name)))
		requirements.Get(v1.LabelInstanceGPUManufacturer).Insert(lowerKabobCase(aws.ToString(gpu.Manufacturer)))
		requirements.Get(v1.LabelInstanceGPUCount).Insert(fmt.Sprint(lo.FromPtr(gpu.Count)))
		requirements.Get(v1.LabelInstanceGPUMemory).Insert(fmt.Sprint(lo.FromPtr(gpu.MemoryInfo.SizeInMiB)))
		if lowerKabobCase(aws.ToString(gpu.Manufacturer)) == "nvidia" {
			requirements.Get(v1.LabelNvidiaGPUPresent).Insert("true")
		}
	}
	// Accelerators - excluding Neuron
	if info.InferenceAcceleratorInfo != nil && len(info.InferenceAcceleratorInfo.Accelerators) == 1 && info.NeuronInfo == nil {
		accelerator := info.InferenceAcceleratorInfo.Accelerators[0]
		requirements.Get(v1.LabelInstanceAcceleratorName).Insert(lowerKabobCase(aws.ToString(accelerator.Name)))
		requirements.Get(v1.LabelInstanceAcceleratorManufacturer).Insert(lowerKabobCase(aws.ToString(accelerator.Manufacturer)))
		requirements.Get(v1.LabelInstanceAcceleratorCount).Insert(fmt.Sprint(lo.FromPtr(accelerator.Count)))
	}
	// Neuron
	if info.NeuronInfo != nil && len(info.NeuronInfo.NeuronDevices) == 1 {
		device := info.NeuronInfo.NeuronDevices[0]
		requirements.Get(v1.LabelInstanceAcceleratorName).Insert(lowerKabobCase(lo.FromPtr(device.Name)))
		requirements.Get(v1.LabelInstanceAcceleratorManufacturer).Insert(lowerKabobCase("aws"))
		requirements.Get(v1.LabelInstanceAcceleratorCount).Insert(fmt.Sprint(lo.FromPtr(device.Count)))
	}
	// Windows Build Version Labels
	if family, ok := amiFamily.(*amifamily.Windows); ok {
		requirements.Get(corev1.LabelWindowsBuild).Insert(family.Build)
	}
	// CPU Manufacturer, valid options: aws, intel, amd
	if info.ProcessorInfo != nil {
		requirements.Get(v1.LabelInstanceCPUManufacturer).Insert(lowerKabobCase(aws.ToString(info.ProcessorInfo.Manufacturer)))
	}
	// CPU Sustained Clock Speed
	if info.ProcessorInfo != nil {
		// Convert from Ghz to Mhz and round to nearest whole number - converting from float64 to int to support Gt and Lt operators
		requirements.Get(v1.LabelInstanceCPUSustainedClockSpeedMhz).Insert(fmt.Sprint(int(math.Round(aws.ToFloat64(info.ProcessorInfo.SustainedClockSpeedInGhz) * 1000))))
	}
	// CPU Burstable - burstable performance instances (e.g. the t-family) earn CPU credits and can throttle to a
	// baseline once credits are exhausted; all other instance types deliver sustained full-core throughput.
	if lo.FromPtr(info.BurstablePerformanceSupported) {
		requirements.Get(v1.LabelInstanceCPUBurstable).Insert("true")
	} else {
		requirements.Get(v1.LabelInstanceCPUBurstable).Insert("false")
	}
	// EBS Max Bandwidth
	if info.EbsInfo != nil && info.EbsInfo.EbsOptimizedInfo != nil && info.EbsInfo.EbsOptimizedSupport == ec2types.EbsOptimizedSupportDefault {
		requirements.Get(v1.LabelInstanceEBSBandwidth).Insert(fmt.Sprint(lo.FromPtr(info.EbsInfo.EbsOptimizedInfo.MaximumBandwidthInMbps)))
	}

	return requirements
}

func getOS(info ec2types.InstanceTypeInfo, amiFamily amifamily.AMIFamily) []string {
	if _, ok := amiFamily.(*amifamily.Windows); ok {
		if getArchitecture(info) == karpv1.ArchitectureAmd64 {
			return []string{string(corev1.Windows)}
		}
		return []string{}
	}
	return []string{string(corev1.Linux)}
}

func getArchitecture(info ec2types.InstanceTypeInfo) string {
	for _, architecture := range info.ProcessorInfo.SupportedArchitectures {
		if value, ok := v1.AWSToKubeArchitectures[string(architecture)]; ok {
			return value
		}
	}
	return fmt.Sprint(info.ProcessorInfo.SupportedArchitectures) // Unrecognized, but used for error printing
}

func computeCapacity(ctx context.Context, info ec2types.InstanceTypeInfo, amiFamily amifamily.AMIFamily,
	blockDeviceMapping []*v1.BlockDeviceMapping, instanceStorePolicy *v1.InstanceStorePolicy,
	networkInterfaces []*v1.NetworkInterface, maxPods *int32, podsPerCore *int32) corev1.ResourceList {

	resourceList := corev1.ResourceList{
		corev1.ResourceCPU:              *cpu(info),
		corev1.ResourceMemory:           *memory(ctx, info),
		corev1.ResourceEphemeralStorage: *ephemeralStorage(info, amiFamily, blockDeviceMapping, instanceStorePolicy),
		corev1.ResourcePods:             *pods(ctx, info, amiFamily, maxPods, podsPerCore, networkInterfaces),
		v1.ResourceAWSPodENI:            *awsPodENI(string(info.InstanceType)),
		v1.ResourceNVIDIAGPU:            *nvidiaGPUs(info),
		v1.ResourceAMDGPU:               *amdGPUs(info),
		v1.ResourceAWSNeuron:            *awsNeuronDevices(info),
		v1.ResourceAWSNeuronCore:        *awsNeuronCores(info),
		v1.ResourceHabanaGaudi:          *habanaGaudis(info),
		v1.ResourceEFA:                  *efas(info, networkInterfaces),
	}
	return resourceList
}

func cpu(info ec2types.InstanceTypeInfo) *resource.Quantity {
	return resources.Quantity(fmt.Sprint(*info.VCpuInfo.DefaultVCpus))
}

func memory(ctx context.Context, info ec2types.InstanceTypeInfo) *resource.Quantity {
	sizeInMib := *info.MemoryInfo.SizeInMiB
	// Gravitons have an extra 64 MiB of cma reserved memory that we can't use
	if len(info.ProcessorInfo.SupportedArchitectures) > 0 && info.ProcessorInfo.SupportedArchitectures[0] == "arm64" {
		sizeInMib -= 64
	}
	mem := resources.Quantity(fmt.Sprintf("%dMi", sizeInMib))
	// Account for VM overhead in calculation
	mem.Sub(resource.MustParse(fmt.Sprintf("%dMi", int64(math.Ceil(float64(mem.Value())*options.FromContext(ctx).VMMemoryOverheadPercent/1024/1024)))))
	return mem
}

// Setting ephemeral-storage to be either the default value, what is defined in blockDeviceMappings, or the combined size of local store volumes.
func ephemeralStorage(info ec2types.InstanceTypeInfo, amiFamily amifamily.AMIFamily, blockDeviceMappings []*v1.BlockDeviceMapping, instanceStorePolicy *v1.InstanceStorePolicy) *resource.Quantity {
	// If local store disks have been configured for node ephemeral-storage, use the total size of the disks.
	if lo.FromPtr(instanceStorePolicy) == v1.InstanceStorePolicyRAID0 {
		if info.InstanceStorageInfo != nil && info.InstanceStorageInfo.TotalSizeInGB != nil {
			return resources.Quantity(fmt.Sprintf("%dG", *info.InstanceStorageInfo.TotalSizeInGB))
		}
	}
	if size := ephemeralStorageFromBlockDeviceMappings(amiFamily, blockDeviceMappings); size != nil {
		return size
	}
	// Return the ephemeralBlockDevice size if defined in ami.
	if ephemeralBlockDevice, ok := lo.Find(amiFamily.DefaultBlockDeviceMappings(), func(item *v1.BlockDeviceMapping) bool {
		return *amiFamily.EphemeralBlockDevice() == *item.DeviceName
	}); ok {
		return quantityFromVolumeSize(ephemeralBlockDevice.EBS.VolumeSize)
	}
	return quantityFromVolumeSize(amifamily.DefaultEBS.VolumeSize)
}

func ephemeralStorageFromBlockDeviceMappings(amiFamily amifamily.AMIFamily, blockDeviceMappings []*v1.BlockDeviceMapping) *resource.Quantity {
	blockDeviceMappings = lo.Compact(blockDeviceMappings)
	if len(blockDeviceMappings) != 0 {
		// First check if there's a root volume configured in blockDeviceMappings.
		if blockDeviceMapping, ok := lo.Find(blockDeviceMappings, func(bdm *v1.BlockDeviceMapping) bool {
			return bdm.RootVolume
		}); ok && blockDeviceMapping.EBS != nil && blockDeviceMapping.EBS.VolumeSize != nil {
			return quantityFromVolumeSize(blockDeviceMapping.EBS.VolumeSize)
		}
		switch amiFamily.(type) {
		case *amifamily.Custom:
			// We can't know if a custom AMI is going to have a volume size.
			last := blockDeviceMappings[len(blockDeviceMappings)-1]
			if last.EBS != nil && last.EBS.VolumeSize != nil {
				return quantityFromVolumeSize(last.EBS.VolumeSize)
			}
			return quantityFromVolumeSize(amifamily.DefaultEBS.VolumeSize)
		default:
			// If a block device mapping exists in the provider for the root volume, use the volume size specified in the provider. If not, use the default
			if blockDeviceMapping, ok := lo.Find(blockDeviceMappings, func(bdm *v1.BlockDeviceMapping) bool {
				return lo.FromPtr(bdm.DeviceName) == *amiFamily.EphemeralBlockDevice()
			}); ok && blockDeviceMapping.EBS != nil && blockDeviceMapping.EBS.VolumeSize != nil {
				return quantityFromVolumeSize(blockDeviceMapping.EBS.VolumeSize)
			}
		}
	}
	return nil
}

func quantityFromVolumeSize(volumeSize *string) *resource.Quantity {
	if volumeSize == nil {
		return nil
	}
	quantity := resource.MustParse(*volumeSize)
	return &quantity
}

// volumeAttachmentLimits returns EC2's maximum EBS attachments for the instance type, less one for the root volume.
func volumeAttachmentLimits(info ec2types.InstanceTypeInfo) map[string]int {
	if info.EbsInfo == nil || info.EbsInfo.MaximumEbsAttachments == nil {
		return nil
	}
	return map[string]int{"ebs.csi.aws.com": int(*info.EbsInfo.MaximumEbsAttachments) - 1}
}

// awsPodENI relies on the VPC resource controller to populate the vpc.amazonaws.com/pod-eni resource
func awsPodENI(instanceTypeName string) *resource.Quantity {
	// https://docs.aws.amazon.com/eks/latest/userguide/security-groups-for-pods.html#supported-instance-types
	limits, ok := Limits[instanceTypeName]
	if ok && limits.IsTrunkingCompatible {
		return resources.Quantity(fmt.Sprint(limits.BranchInterface))
	}
	return resources.Quantity("0")
}

func nvidiaGPUs(info ec2types.InstanceTypeInfo) *resource.Quantity {
	count := int32(0)
	if info.GpuInfo != nil {
		for _, gpu := range info.GpuInfo.Gpus {
			if *gpu.Manufacturer == "NVIDIA" {
				count += *gpu.Count
			}
		}
	}
	return resources.Quantity(fmt.Sprint(count))
}

func amdGPUs(info ec2types.InstanceTypeInfo) *resource.Quantity {
	count := int32(0)
	if info.GpuInfo != nil {
		for _, gpu := range info.GpuInfo.Gpus {
			if *gpu.Manufacturer == "AMD" {
				count += *gpu.Count
			}
		}
	}
	return resources.Quantity(fmt.Sprint(count))
}

func awsNeuronCores(info ec2types.InstanceTypeInfo) *resource.Quantity {
	count := int32(0)
	if info.NeuronInfo != nil {
		neuronDevice := info.NeuronInfo.NeuronDevices[0]
		neuronCorePerDevice := neuronDevice.CoreInfo.Count
		count = *neuronDevice.Count * *neuronCorePerDevice
	}
	return resources.Quantity(fmt.Sprint(count))
}

func awsNeuronDevices(info ec2types.InstanceTypeInfo) *resource.Quantity {
	count := int32(0)
	if info.NeuronInfo != nil {
		for _, device := range info.NeuronInfo.NeuronDevices {
			count += *device.Count
		}
	}
	return resources.Quantity(fmt.Sprint(count))
}

func habanaGaudis(info ec2types.InstanceTypeInfo) *resource.Quantity {
	count := int32(0)
	if info.GpuInfo != nil {
		for _, gpu := range info.GpuInfo.Gpus {
			if *gpu.Manufacturer == "Habana" {
				count += *gpu.Count
			}
		}
	}
	return resources.Quantity(fmt.Sprint(count))
}

func efas(info ec2types.InstanceTypeInfo, networkInterfaces []*v1.NetworkInterface) *resource.Quantity {
	// If the network interface field is specified on the NodeClass, this overrides the EFAs that the instance type supports.
	count := 0
	if networkInterfaces != nil {
		count = lo.CountBy(networkInterfaces, func(nic *v1.NetworkInterface) bool {
			return nic.InterfaceType == v1.InterfaceTypeEFAOnly
		})
	} else if info.NetworkInfo != nil && info.NetworkInfo.EfaInfo != nil && info.NetworkInfo.EfaInfo.MaximumEfaInterfaces != nil {
		count = int(*info.NetworkInfo.EfaInfo.MaximumEfaInterfaces)
	}
	return resources.Quantity(fmt.Sprint(count))
}

func ENILimitedPods(ctx context.Context, info ec2types.InstanceTypeInfo, reservedENIs int, ncNetworkInterfaces []*v1.NetworkInterface) *resource.Quantity {
	// The number of pods per node is calculated using the formula:
	// max number of ENIs * (IPv4 Addresses per ENI -1) + 2
	// https://github.com/awslabs/amazon-eks-ami/blob/main/templates/shared/runtime/eni-max-pods.txt

	// VPC CNI only uses the default network interface
	// https://github.com/aws/amazon-vpc-cni-k8s/blob/3294231c0dce52cfe473bf6c62f47956a3b333b6/scripts/gen_vpc_ip_limits.go#L162
	networkInterfaces := *info.NetworkInfo.NetworkCards[*info.NetworkInfo.DefaultNetworkCardIndex].MaximumNetworkInterfaces

	// EFA-only interfaces consume an ENI and don't support IP networking
	numEFAOnly := lo.CountBy(ncNetworkInterfaces, func(n *v1.NetworkInterface) bool {
		return n.NetworkCardIndex == 0 && n.InterfaceType == v1.InterfaceType(ec2types.NetworkInterfaceTypeEfaOnly)
	})

	usableNetworkInterfaces := lo.Max([]int64{int64(int(networkInterfaces) - reservedENIs - numEFAOnly), 0})
	if usableNetworkInterfaces == 0 {
		return resource.NewQuantity(0, resource.DecimalSI)
	}
	addressesPerInterface := *info.NetworkInfo.Ipv4AddressesPerInterface
	return resources.Quantity(fmt.Sprint(usableNetworkInterfaces*(int64(addressesPerInterface)-1) + 2))
}

func privateIPv4Address(instanceTypeName string) *resource.Quantity {
	//https://github.com/aws/amazon-vpc-resource-controller-k8s/blob/ecbd6965a0100d9a070110233762593b16023287/pkg/provider/ip/provider.go#L297
	limits, ok := Limits[instanceTypeName]
	if !ok {
		return resources.Quantity("0")
	}
	return resources.Quantity(fmt.Sprint(limits.IPv4PerInterface - 1))
}

func systemReservedResources(systemReserved map[string]string) corev1.ResourceList {
	return lo.MapEntries(systemReserved, func(k string, v string) (corev1.ResourceName, resource.Quantity) {
		return corev1.ResourceName(k), resource.MustParse(v)
	})
}

func kubeReservedResources(cpus, pods *resource.Quantity, kubeReserved map[string]string) corev1.ResourceList {
	resources := corev1.ResourceList{
		corev1.ResourceMemory:           resource.MustParse(fmt.Sprintf("%dMi", (11*pods.Value())+255)),
		corev1.ResourceEphemeralStorage: resource.MustParse("1Gi"), // default kube-reserved ephemeral-storage
	}
	// kube-reserved Computed from
	// https://github.com/bottlerocket-os/bottlerocket/pull/1388/files#diff-bba9e4e3e46203be2b12f22e0d654ebd270f0b478dd34f40c31d7aa695620f2fR611
	for _, cpuRange := range []struct {
		start      int64
		end        int64
		percentage float64
	}{
		{start: 0, end: 1000, percentage: 0.06},
		{start: 1000, end: 2000, percentage: 0.01},
		{start: 2000, end: 4000, percentage: 0.005},
		{start: 4000, end: 1 << 31, percentage: 0.0025},
	} {
		if cpu := cpus.MilliValue(); cpu >= cpuRange.start {
			r := float64(cpuRange.end - cpuRange.start)
			if cpu < cpuRange.end {
				r = float64(cpu - cpuRange.start)
			}
			cpuOverhead := resources.Cpu()
			cpuOverhead.Add(*resource.NewMilliQuantity(int64(r*cpuRange.percentage), resource.DecimalSI))
			resources[corev1.ResourceCPU] = *cpuOverhead
		}
	}
	return lo.Assign(resources, lo.MapEntries(kubeReserved, func(k string, v string) (corev1.ResourceName, resource.Quantity) {
		return corev1.ResourceName(k), resource.MustParse(v)
	}))
}

func evictionThreshold(memory *resource.Quantity, storage *resource.Quantity, evictionHard map[string]string) corev1.ResourceList {
	overhead := corev1.ResourceList{
		corev1.ResourceMemory:           memoryEvictionThreshold(memory, evictionHard),
		corev1.ResourceEphemeralStorage: resource.MustParse(fmt.Sprint(math.Ceil(float64(storage.Value()) / 100 * 10))),
	}

	override := corev1.ResourceList{}
	// Only use evictionHard for allocatable memory calculation
	// evictionSoft should not impact allocatable capacity as it's only a warning threshold
	// See: https://kubernetes.io/docs/tasks/administer-cluster/reserve-compute-resources/#eviction-thresholds
	if threshold, ok := computeEvictionSignal(*storage, evictionHard[NodeFSAvailable]); ok {
		override[corev1.ResourceEphemeralStorage] = threshold
	}
	// Assign merges maps from left to right so overrides will always be taken last
	return lo.Assign(overhead, override)
}

func memoryEvictionThreshold(memory *resource.Quantity, evictionHard map[string]string) resource.Quantity {
	if threshold, ok := computeEvictionSignal(*memory, evictionHard[MemoryAvailable]); ok {
		return threshold
	}
	return resource.MustParse("100Mi")
}

func applyDiscoveredMemoryCapacity(it *cloudprovider.InstanceType, capacity resource.Quantity, evictionHard map[string]string) {
	it.Capacity[corev1.ResourceMemory] = capacity
	it.Overhead.EvictionThreshold[corev1.ResourceMemory] = memoryEvictionThreshold(&capacity, evictionHard)
}

func pods(ctx context.Context, info ec2types.InstanceTypeInfo, amiFamily amifamily.AMIFamily, maxPods *int32, podsPerCore *int32, ncNetworkInterfaces []*v1.NetworkInterface) *resource.Quantity {
	var count int64
	switch {
	case maxPods != nil:
		count = int64(lo.FromPtr(maxPods))
	case amiFamily.FeatureFlags().SupportsENILimitedPodDensity:
		count = ENILimitedPods(ctx, info, options.FromContext(ctx).ReservedENIs, ncNetworkInterfaces).Value()
	default:
		count = 110

	}
	if lo.FromPtr(podsPerCore) > 0 && amiFamily.FeatureFlags().PodsPerCoreEnabled {
		count = lo.Min([]int64{int64(lo.FromPtr(podsPerCore)) * int64(lo.FromPtr(info.VCpuInfo.DefaultVCpus)), count})
	}
	return resources.Quantity(fmt.Sprint(count))
}

func lowerKabobCase(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, " ", "-"))
}

// computeEvictionSignal computes the resource quantity value for an eviction signal value, computed off the
// base capacity value if the signal value is a percentage or as a resource quantity if the signal value isn't a percentage.
// It returns false if the value is unset or ValidateKubeletConfig rejects it, so the caller keeps its default. A rejected
// NodeClass can't launch nodes, but its instance types are still resolved, such as for the nodes it already has.
func computeEvictionSignal(capacity resource.Quantity, signalValue string) (resource.Quantity, bool) {
	if percentage, ok := strings.CutSuffix(signalValue, "%"); ok {
		p, err := strconv.ParseFloat(percentage, 64)
		// ParseFloat also parses "NaN", which the range check can't catch
		if err != nil || math.IsNaN(p) || p < 0 || p > 100 {
			return resource.Quantity{}, false
		}
		// Setting percentage value to 100% is considered disabling the threshold according to
		// https://kubernetes.io/docs/reference/config-api/kubelet-config.v1beta1/
		if p == 100 {
			p = 0
		}
		// Calculation is node.capacity * signalValue if percentage
		// From https://kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/#eviction-signals
		signalValue = fmt.Sprint(math.Ceil(capacity.AsApproximateFloat64() / 100 * p))
	}
	q, err := resource.ParseQuantity(signalValue)
	return q, err == nil && q.Sign() >= 0
}
