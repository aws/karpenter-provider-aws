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
	"strconv"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/awslabs/operatorpkg/docs"
	"github.com/awslabs/operatorpkg/wellknown"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/labels"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
)

func init() {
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
	AMIFamilyBottlerocket                          = "Bottlerocket"
	AMIFamilyAL2                                   = "AL2"
	AMIFamilyAL2023                                = "AL2023"
	AMIFamilyUbuntu                                = "Ubuntu"
	AMIFamilyWindows2019                           = "Windows2019"
	AMIFamilyWindows2022                           = "Windows2022"
	AMIFamilyWindows2025                           = "Windows2025"
	AMIFamilyCustom                                = "Custom"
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

	// +labels:bound
	LabelCapacityReservationID = apis.Group + "/capacity-reservation-id"
	// +labels:bound
	LabelCapacityReservationType = apis.Group + "/capacity-reservation-type"
	// +labels:bound
	LabelCapacityReservationInterruptible = apis.Group + "/capacity-reservation-interruptible"
	// +labels:bound
	LabelInstanceHypervisor = apis.Group + "/instance-hypervisor"
	// +labels:bound
	LabelInstanceEncryptionInTransitSupported = apis.Group + "/instance-encryption-in-transit-supported"
	// +labels:bound
	LabelInstanceCategory = apis.Group + "/instance-category"
	// +labels:bound
	LabelInstanceCapabilityFlex = apis.Group + "/instance-capability-flex"
	// +labels:bound
	LabelInstanceFamily = apis.Group + "/instance-family"
	// +labels:bound
	LabelInstanceGeneration = apis.Group + "/instance-generation"
	// +labels:bound
	LabelInstanceLocalNVME = apis.Group + "/instance-local-nvme"
	// +labels:bound
	LabelInstanceSize = apis.Group + "/instance-size"
	// +labels:bound
	LabelInstanceCPU = apis.Group + "/instance-cpu"
	// +labels:bound
	LabelInstanceCPUManufacturer = apis.Group + "/instance-cpu-manufacturer"
	// +labels:bound
	LabelInstanceCPUSustainedClockSpeedMhz = apis.Group + "/instance-cpu-sustained-clock-speed-mhz"
	// +labels:bound
	LabelInstanceMemory = apis.Group + "/instance-memory"
	// +labels:bound
	LabelInstanceEBSBandwidth = apis.Group + "/instance-ebs-bandwidth"
	// +labels:bound
	LabelInstanceNetworkBandwidth = apis.Group + "/instance-network-bandwidth"
	// +labels:bound
	LabelInstanceGPUName = apis.Group + "/instance-gpu-name"
	// +labels:bound
	LabelInstanceGPUManufacturer = apis.Group + "/instance-gpu-manufacturer"
	// +labels:bound
	LabelInstanceGPUCount = apis.Group + "/instance-gpu-count"
	// +labels:bound
	LabelInstanceGPUMemory = apis.Group + "/instance-gpu-memory"
	// +labels:bound
	LabelInstanceAcceleratorName = apis.Group + "/instance-accelerator-name"
	// +labels:bound
	LabelInstanceAcceleratorManufacturer = apis.Group + "/instance-accelerator-manufacturer"
	// +labels:bound
	LabelInstanceAcceleratorCount = apis.Group + "/instance-accelerator-count"
	// +labels:bound
	LabelNodeClass = apis.Group + "/ec2nodeclass"
	// +labels:bound
	LabelInstanceTenancy = apis.Group + "/instance-tenancy"
	// +labels:bound
	LabelPlacementGroupID = apis.Group + "/placement-group-id"
	// +labels:bound
	LabelPlacementGroupPartition = apis.Group + "/placement-group-partition"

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

	NameTagKey = "Name"
)

// LabelOptions returns the AWS provider's label policy as a fresh list: core's options, with the EBS CSI driver's
// zone label added as an alias of the zone label, followed by the AWS options. Binaries pass it to Register.
func LabelOptions() []labels.Option {
	opts := karpv1.LabelOptions()
	for i := range opts {
		if opts[i].Key == corev1.LabelTopologyZone {
			opts[i].Aliases = append(opts[i].Aliases, "topology.ebs.csi.aws.com/zone")
		}
	}
	return append(opts, awsOptions()...)
}

// awsOptions returns the AWS provider's own options. It omits the keys core already registers, which labels.Register would
// reject as duplicates.
func awsOptions() []labels.Option {
	return []labels.Option{
		{Domain: apis.Group},
		// OSS Karpenter can share the karpenter.sh CRDs with EKS Auto Mode. EKS's keys are rejected in Go on the
		// NodePools this binary owns (NodeClaims have no Go label check), and admission leaves the domain open for EKS.
		{Domain: "eks.amazonaws.com", AdmissionUnrestricted: true},
		{Key: LabelCapacityReservationID, Binds: []*string{&LabelCapacityReservationID, &cloudprovider.ReservationIDLabel}, DenyOn: []labels.Resource{labels.NodeOverlay}},
		{Key: LabelCapacityReservationType, Binds: []*string{&LabelCapacityReservationType}, DenyOn: []labels.Resource{labels.NodeOverlay}},
		{Key: LabelCapacityReservationInterruptible, Binds: []*string{&LabelCapacityReservationInterruptible}, DenyOn: []labels.Resource{labels.NodeOverlay}},
		{Key: LabelInstanceHypervisor, Binds: []*string{&LabelInstanceHypervisor}},
		{Key: LabelInstanceEncryptionInTransitSupported, Binds: []*string{&LabelInstanceEncryptionInTransitSupported}},
		{Key: LabelInstanceCategory, Binds: []*string{&LabelInstanceCategory}},
		{Key: LabelInstanceCapabilityFlex, Binds: []*string{&LabelInstanceCapabilityFlex}},
		{Key: LabelInstanceFamily, Binds: []*string{&LabelInstanceFamily}},
		{Key: LabelInstanceGeneration, Binds: []*string{&LabelInstanceGeneration}},
		{Key: LabelInstanceSize, Binds: []*string{&LabelInstanceSize}},
		{Key: LabelInstanceLocalNVME, Binds: []*string{&LabelInstanceLocalNVME}},
		{Key: LabelInstanceCPU, Binds: []*string{&LabelInstanceCPU}},
		{Key: LabelInstanceCPUManufacturer, Binds: []*string{&LabelInstanceCPUManufacturer}},
		{Key: LabelInstanceCPUSustainedClockSpeedMhz, Binds: []*string{&LabelInstanceCPUSustainedClockSpeedMhz}},
		{Key: LabelInstanceMemory, Binds: []*string{&LabelInstanceMemory}},
		{Key: LabelInstanceEBSBandwidth, Binds: []*string{&LabelInstanceEBSBandwidth}},
		{Key: LabelInstanceNetworkBandwidth, Binds: []*string{&LabelInstanceNetworkBandwidth}},
		{Key: LabelInstanceGPUName, Binds: []*string{&LabelInstanceGPUName}},
		{Key: LabelInstanceGPUManufacturer, Binds: []*string{&LabelInstanceGPUManufacturer}},
		{Key: LabelInstanceGPUCount, Binds: []*string{&LabelInstanceGPUCount}},
		{Key: LabelInstanceGPUMemory, Binds: []*string{&LabelInstanceGPUMemory}},
		{Key: LabelNvidiaGPUPresent},
		{Key: LabelInstanceAcceleratorName, Binds: []*string{&LabelInstanceAcceleratorName}},
		{Key: LabelInstanceAcceleratorManufacturer, Binds: []*string{&LabelInstanceAcceleratorManufacturer}},
		{Key: LabelInstanceAcceleratorCount, Binds: []*string{&LabelInstanceAcceleratorCount}},
		{Key: LabelTopologyZoneID},
		{Key: LabelInstanceTenancy, Binds: []*string{&LabelInstanceTenancy}, KnownValues: []string{string(ec2types.TenancyDefault), string(ec2types.TenancyDedicated)}},
		// Karpenter sets the NodeClass label from the NodePool's nodeClassRef, so NodePools may not set it. It's
		// well-known, so pods may select it (kubernetes-sigs/karpenter#3422).
		{Key: LabelNodeClass, Binds: []*string{&LabelNodeClass}, DenyOn: []labels.Resource{labels.NodePool}},
		{Key: LabelPlacementGroupID, Binds: []*string{&LabelPlacementGroupID}, DenyOn: []labels.Resource{labels.NodeOverlay}},
		{Key: LabelPlacementGroupPartition, Binds: []*string{&LabelPlacementGroupPartition}, DenyOn: []labels.Resource{labels.NodeOverlay}},
	}
}

// Register registers the label policy opts with labels.Register, then writes tagKeys into the tag-key vars, then adds
// the reserved capacity labels, which read bound label vars, to cloudprovider.ReservedCapacityLabels. Binaries call it
// once, as the first statement in main; a second call returns labels.Register's error and changes nothing.
func Register(opts []labels.Option, tagKeys TagKeys) error {
	if err := labels.Register(opts...); err != nil {
		return err
	}
	registerTagKeys(tagKeys)
	insertReservedCapacityLabels()
	return nil
}

// insertReservedCapacityLabels adds the labels that only exist on reserved offerings to
// cloudprovider.ReservedCapacityLabels. capacity-reservation-interruptible isn't one of them today, although only
// reserved offerings carry it; that's a known gap, out of scope here.
func insertReservedCapacityLabels() {
	cloudprovider.ReservedCapacityLabels.Insert(LabelCapacityReservationID, LabelCapacityReservationType)
}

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
