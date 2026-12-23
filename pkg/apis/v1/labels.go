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

package v1

import (
	"fmt"
	"regexp"
	"strconv"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/awslabs/operatorpkg/docs"
	"github.com/awslabs/operatorpkg/wellknown"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	coreapis "sigs.k8s.io/karpenter/pkg/apis"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
)

func init() {
	karpv1.RestrictedLabelDomains = karpv1.RestrictedLabelDomains.Insert(RestrictedLabelDomains...)
	karpv1.WellKnownLabels = karpv1.WellKnownLabels.Insert(
		LabelCapacityReservationID,
		LabelCapacityReservationType,
		LabelCapacityReservationInterruptible,
		LabelInstanceHypervisor,
		LabelInstanceEncryptionInTransitSupported,
		LabelInstanceCategory,
		LabelInstanceCapabilityFlex,
		LabelInstanceFamily,
		LabelInstanceGeneration,
		LabelInstanceSize,
		LabelInstanceLocalNVME,
		LabelInstanceCPU,
		LabelInstanceCPUManufacturer,
		LabelInstanceCPUSustainedClockSpeedMhz,
		LabelInstanceMemory,
		LabelInstanceEBSBandwidth,
		LabelInstanceNetworkBandwidth,
		LabelInstanceGPUName,
		LabelInstanceGPUManufacturer,
		LabelInstanceGPUCount,
		LabelInstanceGPUMemory,
		LabelNvidiaGPUPresent,
		LabelInstanceAcceleratorName,
		LabelInstanceAcceleratorManufacturer,
		LabelInstanceAcceleratorCount,
		LabelTopologyZoneID,
		LabelInstanceTenancy,
		corev1.LabelWindowsBuild,
		LabelPlacementGroupID,
		LabelPlacementGroupPartition,
	)

	karpv1.WellKnownValuesForRequirements[LabelInstanceTenancy] = sets.New(string(ec2types.TenancyDedicated), string(ec2types.TenancyDefault))

	karpv1.WellKnownResources.Insert(
		ResourceAWSPodENI,
		ResourceAWSNeuron,
		ResourceAWSNeuronCore,
		ResourceHabanaGaudi,
		ResourceEFA,
	)
}

var (
	TerminationFinalizer   = apis.Group + "/termination"
	AWSToKubeArchitectures = map[string]string{
		"x86_64":                 karpv1.ArchitectureAmd64,
		karpv1.ArchitectureArm64: karpv1.ArchitectureArm64,
	}
	WellKnownArchitectures = sets.New[string](
		karpv1.ArchitectureAmd64,
		karpv1.ArchitectureArm64,
	)
	WellKnownResources = sets.New[corev1.ResourceName](
		corev1.ResourceCPU,
		corev1.ResourceMemory,
		corev1.ResourceEphemeralStorage,
		corev1.ResourcePods,
		ResourceAWSPodENI,
		ResourceNVIDIAGPU,
		ResourceAMDGPU,
		ResourceAWSNeuron,
		ResourceAWSNeuronCore,
		ResourceHabanaGaudi,
		ResourceEFA,
	)
	WellKnownExoticResources = sets.New[corev1.ResourceName](
		ResourceNVIDIAGPU,
		ResourceAMDGPU,
		ResourceAWSNeuron,
		ResourceAWSNeuronCore,
		ResourceHabanaGaudi,
	)
	RestrictedLabelDomains = []string{
		apis.Group,
	}
	RestrictedTagPatterns = []*regexp.Regexp{
		// Adheres to cluster name pattern matching as specified in the API spec
		// https://docs.aws.amazon.com/eks/latest/APIReference/API_CreateCluster.html
		regexp.MustCompile(`^kubernetes\.io/cluster/[0-9A-Za-z][A-Za-z0-9\-_]*$`),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(NodePoolTagKey))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(EKSClusterNameTagKey))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(NodeClassTagKey))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(NodeClaimTagKey))),
	}
	AMIFamilyBottlerocket                          = "Bottlerocket"
	AMIFamilyAL2                                   = "AL2"
	AMIFamilyAL2023                                = "AL2023"
	AMIFamilyUbuntu                                = "Ubuntu"
	AMIFamilyWindows2019                           = "Windows2019"
	AMIFamilyWindows2022                           = "Windows2022"
	AMIFamilyWindows2025                           = "Windows2025"
	AMIFamilyCustom                                = "Custom"
	AliasAMIFamilies                               = []string{AMIFamilyAL2, AMIFamilyAL2023, AMIFamilyBottlerocket, AMIFamilyWindows2019, AMIFamilyWindows2022, AMIFamilyWindows2025}
	Windows2019                                    = "2019"
	Windows2022                                    = "2022"
	Windows2025                                    = "2025"
	WindowsCore                                    = "Core"
	Windows2019Build                               = "10.0.17763"
	Windows2022Build                               = "10.0.20348"
	Windows2025Build                               = "10.0.26100"
	ResourceNVIDIAGPU          corev1.ResourceName = "nvidia.com/gpu"
	ResourceAMDGPU             corev1.ResourceName = "amd.com/gpu"
	ResourceAWSNeuron          corev1.ResourceName = "aws.amazon.com/neuron"
	ResourceAWSNeuronCore      corev1.ResourceName = "aws.amazon.com/neuroncore"
	ResourceHabanaGaudi        corev1.ResourceName = "habana.ai/gaudi"
	ResourceAWSPodENI          corev1.ResourceName = "vpc.amazonaws.com/pod-eni"
	ResourcePrivateIPv4Address corev1.ResourceName = "vpc.amazonaws.com/PrivateIPv4Address"
	ResourceEFA                corev1.ResourceName = "vpc.amazonaws.com/efa"

	LabelCapacityReservationID                = apis.Group + "/capacity-reservation-id"
	LabelCapacityReservationType              = apis.Group + "/capacity-reservation-type"
	LabelCapacityReservationInterruptible     = apis.Group + "/capacity-reservation-interruptible"
	LabelInstanceHypervisor                   = apis.Group + "/instance-hypervisor"
	LabelInstanceEncryptionInTransitSupported = apis.Group + "/instance-encryption-in-transit-supported"
	LabelInstanceCategory                     = apis.Group + "/instance-category"
	LabelInstanceCapabilityFlex               = apis.Group + "/instance-capability-flex"
	LabelInstanceFamily                       = apis.Group + "/instance-family"
	LabelInstanceGeneration                   = apis.Group + "/instance-generation"
	LabelInstanceLocalNVME                    = apis.Group + "/instance-local-nvme"
	LabelInstanceSize                         = apis.Group + "/instance-size"
	LabelInstanceCPU                          = apis.Group + "/instance-cpu"
	LabelInstanceCPUManufacturer              = apis.Group + "/instance-cpu-manufacturer"
	LabelInstanceCPUSustainedClockSpeedMhz    = apis.Group + "/instance-cpu-sustained-clock-speed-mhz"
	LabelInstanceMemory                       = apis.Group + "/instance-memory"
	LabelInstanceEBSBandwidth                 = apis.Group + "/instance-ebs-bandwidth"
	LabelInstanceNetworkBandwidth             = apis.Group + "/instance-network-bandwidth"
	LabelInstanceGPUName                      = apis.Group + "/instance-gpu-name"
	LabelInstanceGPUManufacturer              = apis.Group + "/instance-gpu-manufacturer"
	LabelInstanceGPUCount                     = apis.Group + "/instance-gpu-count"
	LabelInstanceGPUMemory                    = apis.Group + "/instance-gpu-memory"
	LabelInstanceAcceleratorName              = apis.Group + "/instance-accelerator-name"
	LabelInstanceAcceleratorManufacturer      = apis.Group + "/instance-accelerator-manufacturer"
	LabelInstanceAcceleratorCount             = apis.Group + "/instance-accelerator-count"
	LabelNodeClass                            = apis.Group + "/ec2nodeclass"
	LabelInstanceTenancy                      = apis.Group + "/instance-tenancy"
	LabelPlacementGroupID                     = apis.Group + "/placement-group-id"
	LabelPlacementGroupPartition              = apis.Group + "/placement-group-partition"

	LabelTopologyZoneID = "topology.k8s.aws/zone-id"
	// LabelNvidiaGPUPresent is set on NVIDIA GPU instance types. See designs/nvidia-gpu-present-label.md.
	LabelNvidiaGPUPresent = "nvidia.com/gpu.present"

	AnnotationEC2NodeClassHash               = apis.Group + "/ec2nodeclass-hash"
	AnnotationClusterNameTaggedCompatability = apis.CompatibilityGroup + "/cluster-name-tagged"
	AnnotationEC2NodeClassHashVersion        = apis.Group + "/ec2nodeclass-hash-version"
	AnnotationInstanceTagged                 = apis.Group + "/tagged"
	AnnotationInstanceProfile                = apis.Group + "/instance-profile-name"
	AnnotationNVIDIAConsumableCapacity       = apis.Group + "/nvidia-consumable-capacity"
	AnnotationCapacityReservationMigrated    = apis.Group + "/capacity-reservation-migrated"

	NodeClaimTagKey          = coreapis.Group + "/nodeclaim"
	NameTagKey               = "Name"
	NodePoolTagKey           = karpv1.NodePoolLabelKey
	NodeClassTagKey          = LabelNodeClass
	LaunchTemplateNamePrefix = apis.Group
	EKSClusterNameTagKey     = "eks:eks-cluster-name"
)

var trueValue = strconv.FormatBool(true)

var (
	EC2NodeClassHashAnnotation = wellknown.Annotation{
		Name:    AnnotationEC2NodeClassHash,
		Example: "5763643673275251833",
		UsedOn:  []runtime.Object{&EC2NodeClass{}, &karpv1.NodeClaim{}},
		Help: "Karpenter sets this to a hash of the EC2NodeClass, on the EC2NodeClass and on each NodeClaim it " +
			"launches. A NodeClaim whose hash differs from its EC2NodeClass's is drifted.",
		Stage:        docs.Alpha,
		InternalOnly: true,
	}
	EC2NodeClassHashVersionAnnotation = wellknown.Annotation{
		Name:    AnnotationEC2NodeClassHashVersion,
		Example: EC2NodeClassHashVersion,
		UsedOn:  []runtime.Object{&EC2NodeClass{}, &karpv1.NodeClaim{}},
		Help: "Karpenter sets this to the version of the karpenter.k8s.aws/ec2nodeclass-hash algorithm. Hashes " +
			"are only compared when versions match; when the version changes, Karpenter rehashes NodeClaims " +
			"instead of drifting them.",
		Values:       []docs.Value{{Name: EC2NodeClassHashVersion, Help: "The current hash version."}},
		Stage:        docs.Alpha,
		InternalOnly: true,
	}
	InstanceTaggedAnnotation = wellknown.Annotation{
		Name:    AnnotationInstanceTagged,
		Example: trueValue,
		UsedOn:  []runtime.Object{&karpv1.NodeClaim{}},
		Help: "Karpenter sets this once it has tagged the NodeClaim's EC2 instance with its Name, " +
			"karpenter.sh/nodeclaim, and eks:eks-cluster-name tags.",
		Values:       []docs.Value{{Name: trueValue, Help: "The instance is tagged."}},
		Stage:        docs.Alpha,
		InternalOnly: true,
	}
	ClusterNameTaggedAnnotation = wellknown.Annotation{
		Name:    AnnotationClusterNameTaggedCompatability,
		Example: trueValue,
		UsedOn:  []runtime.Object{&karpv1.NodeClaim{}},
		Help: "Karpenter sets this once it has tagged the NodeClaim's EC2 instance with the eks:eks-cluster-name " +
			"tag, so instances tagged before that tag was introduced are tagged again.",
		Values:       []docs.Value{{Name: trueValue, Help: "The instance has the eks:eks-cluster-name tag."}},
		Stage:        docs.Alpha,
		InternalOnly: true,
	}
	InstanceProfileAnnotation = wellknown.Annotation{
		Name:    AnnotationInstanceProfile,
		Example: "my-cluster_15263850463527461230",
		UsedOn:  []runtime.Object{&karpv1.NodeClaim{}},
		Help: "Karpenter sets this to the name of the instance profile the NodeClaim's instance was launched " +
			"with. Instance profiles still referenced by a NodeClaim are not garbage collected, so they outlive " +
			"a change to the EC2NodeClass's role.",
		Stage:        docs.Alpha,
		InternalOnly: true,
	}
	CapacityReservationMigratedAnnotation = wellknown.Annotation{
		Name:    AnnotationCapacityReservationMigrated,
		Example: "cr-56fac701cc1951b03",
		UsedOn:  []runtime.Object{&karpv1.NodeClaim{}},
		Help: "With the ReservedCapacityMigration feature gate, Karpenter sets this to the capacity reservation it " +
			"re-targets the NodeClaim's running instance at, and relabels the NodeClaim reserved only once EC2 covers " +
			"the instance with that reservation. Instances re-targeted outside Karpenter don't have it and keep their labels.",
		Stage:        docs.Alpha,
		InternalOnly: true,
	}
)

// AWSAnnotations are the well known annotations the AWS provider reads or writes.
var AWSAnnotations = []wellknown.Annotation{
	EC2NodeClassHashAnnotation,
	EC2NodeClassHashVersionAnnotation,
	InstanceTaggedAnnotation,
	ClusterNameTaggedAnnotation,
	InstanceProfileAnnotation,
	CapacityReservationMigratedAnnotation,
}
