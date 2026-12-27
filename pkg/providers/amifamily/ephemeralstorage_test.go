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

package amifamily

import (
	"context"
	"math"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
)

func TestComputeEphemeralStorageVolumeSizeGiB(t *testing.T) {
	tests := []struct {
		name              string
		requests          corev1.ResourceList
		overhead          string
		minVolumeSize     string
		defaultVolumeSize string
		wantGiB           int64
	}{
		{
			name:              "zero requests falls back to max of overhead, minimum and AMI default",
			requests:          corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("0")},
			overhead:          "10Gi",
			minVolumeSize:     "20Gi",
			defaultVolumeSize: "20Gi",
			wantGiB:           20,
		},
		{
			name:              "missing ephemeral-storage request",
			requests:          corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			overhead:          "10Gi",
			minVolumeSize:     "20Gi",
			defaultVolumeSize: "20Gi",
			wantGiB:           20,
		},
		{
			name:              "nil requests",
			overhead:          "10Gi",
			minVolumeSize:     "20Gi",
			defaultVolumeSize: "20Gi",
			wantGiB:           20,
		},
		{
			name:              "sum of requests plus overhead",
			requests:          corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("30Gi")},
			overhead:          "10Gi",
			minVolumeSize:     "20Gi",
			defaultVolumeSize: "20Gi",
			wantGiB:           40,
		},
		{
			name:              "sub-GiB requests round up once",
			requests:          corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("500Mi")},
			overhead:          "500Mi",
			minVolumeSize:     "1Gi",
			defaultVolumeSize: "1Gi",
			wantGiB:           1,
		},
		{
			name:              "minimum volume size floor",
			requests:          corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("5Gi")},
			overhead:          "10Gi",
			minVolumeSize:     "50Gi",
			defaultVolumeSize: "20Gi",
			wantGiB:           50,
		},
		{
			name:              "AMI family default floor is never shrunk",
			requests:          corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("30Gi")},
			overhead:          "10Gi",
			minVolumeSize:     "20Gi",
			defaultVolumeSize: "50Gi",
			wantGiB:           50,
		},
		{
			name:              "zero overhead sizes to requests with floor",
			requests:          corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("45Gi")},
			overhead:          "0",
			minVolumeSize:     "20Gi",
			defaultVolumeSize: "20Gi",
			wantGiB:           45,
		},
		{
			name:              "very large requests are capped at the EBS limit",
			requests:          corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("100000Gi")},
			overhead:          "10Gi",
			minVolumeSize:     "20Gi",
			defaultVolumeSize: "20Gi",
			wantGiB:           options.MaxEphemeralStorageVolumeSizeGiB,
		},
		{
			name:              "near int64 max requests do not overflow",
			requests:          corev1.ResourceList{corev1.ResourceEphemeralStorage: *resource.NewQuantity(math.MaxInt64, resource.BinarySI)},
			overhead:          "10Gi",
			minVolumeSize:     "20Gi",
			defaultVolumeSize: "20Gi",
			wantGiB:           options.MaxEphemeralStorageVolumeSizeGiB,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeEphemeralStorageVolumeSizeGiB(tc.requests,
				resource.MustParse(tc.overhead),
				resource.MustParse(tc.minVolumeSize),
				resource.MustParse(tc.defaultVolumeSize))
			if got != tc.wantGiB {
				t.Fatalf("expected %dGi, got %dGi", tc.wantGiB, got)
			}
		})
	}
}

func testSizingContext(overhead, minVolumeSize string) context.Context {
	return options.ToContext(context.Background(), &options.Options{
		EphemeralStorageOverhead:      overhead,
		EphemeralStorageMinVolumeSize: minVolumeSize,
	})
}

func testNodeClaim(requests corev1.ResourceList) *karpv1.NodeClaim {
	return &karpv1.NodeClaim{Spec: karpv1.NodeClaimSpec{Resources: karpv1.ResourceRequirements{Requests: requests}}}
}

func TestResolveEphemeralStorageBlockDeviceMappings(t *testing.T) {
	al2023 := AL2023{Options: &Options{}}
	windows := Windows{Options: &Options{}, Version: v1.Windows2022}
	bottlerocket := Bottlerocket{Options: &Options{}}
	custom := Custom{Options: &Options{}}
	ctx := testSizingContext("10Gi", "20Gi")
	requests30Gi := corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("30Gi")}

	t.Run("sizes default AL2023 root volume from NodeClaim requests without mutating DefaultEBS", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{}
		bdms := al2023.DefaultBlockDeviceMappings()
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), al2023, bdms)
		if len(got) != 1 || aws.ToString(got[0].DeviceName) != "/dev/xvda" || aws.ToString(got[0].EBS.VolumeSize) != "40Gi" {
			t.Fatalf("unexpected mappings: %+v", got)
		}
		if aws.ToString(DefaultEBS.VolumeSize) != "20Gi" {
			t.Fatalf("global DefaultEBS was mutated: %s", aws.ToString(DefaultEBS.VolumeSize))
		}
		if aws.ToString(bdms[0].EBS.VolumeSize) != "20Gi" {
			t.Fatalf("input mappings were mutated: %s", aws.ToString(bdms[0].EBS.VolumeSize))
		}
	})

	t.Run("static volumeSize takes precedence", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{
			{DeviceName: aws.String("/dev/xvda"), RootVolume: true, EBS: &v1.BlockDevice{VolumeSize: aws.String("100Gi")}},
		}}}
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), al2023, nodeClass.Spec.BlockDeviceMappings)
		if aws.ToString(got[0].EBS.VolumeSize) != "100Gi" {
			t.Fatalf("expected static 100Gi, got %s", aws.ToString(got[0].EBS.VolumeSize))
		}
		if got[0] != nodeClass.Spec.BlockDeviceMappings[0] {
			t.Fatal("expected the original mapping to be returned unchanged")
		}
	})

	t.Run("CEL volumeSize expression takes precedence", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{
			{DeviceName: aws.String("/dev/xvda"), EBS: &v1.BlockDevice{VolumeSize: aws.String("vcpus * 50")}},
		}}}
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), al2023, nodeClass.Spec.BlockDeviceMappings)
		if aws.ToString(got[0].EBS.VolumeSize) != "vcpus * 50" {
			t.Fatalf("expected CEL expression unchanged, got %s", aws.ToString(got[0].EBS.VolumeSize))
		}
	})

	t.Run("sizes root volume marker with no volumeSize", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{
			{RootVolume: true, EBS: &v1.BlockDevice{VolumeType: aws.String("gp3")}},
		}}}
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), al2023, nodeClass.Spec.BlockDeviceMappings)
		if aws.ToString(got[0].EBS.VolumeSize) != "40Gi" {
			t.Fatalf("expected 40Gi, got %s", aws.ToString(got[0].EBS.VolumeSize))
		}
		if aws.ToString(nodeClass.Spec.BlockDeviceMappings[0].EBS.VolumeSize) != "" {
			t.Fatal("NodeClass spec was mutated")
		}
	})

	t.Run("does not add a root device when explicit mappings omit it", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{
			{DeviceName: aws.String("/dev/xvdb"), EBS: &v1.BlockDevice{VolumeSize: aws.String("200Gi")}},
		}}}
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), al2023, nodeClass.Spec.BlockDeviceMappings)
		if len(got) != 1 || aws.ToString(got[0].DeviceName) != "/dev/xvdb" || aws.ToString(got[0].EBS.VolumeSize) != "200Gi" {
			t.Fatalf("unexpected mappings: %+v", got)
		}
	})

	t.Run("Bottlerocket keeps its small root device and sizes the ephemeral device", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{}
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), bottlerocket, bottlerocket.DefaultBlockDeviceMappings())
		if len(got) != 2 || aws.ToString(got[0].EBS.VolumeSize) != "6Gi" || aws.ToString(got[1].EBS.VolumeSize) != "40Gi" {
			t.Fatalf("unexpected Bottlerocket mappings: %+v", got)
		}
	})

	t.Run("Windows never shrinks below its 50Gi default root volume", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{}
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), windows, windows.DefaultBlockDeviceMappings())
		if len(got) != 1 || aws.ToString(got[0].EBS.VolumeSize) != "50Gi" {
			t.Fatalf("unexpected Windows mappings: %+v", got)
		}
	})

	t.Run("Custom AMI family is left alone", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{}
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), custom, nil)
		if got != nil {
			t.Fatalf("expected nil mappings, got %+v", got)
		}
	})

	t.Run("RAID0 instance store policy skips dynamic EBS sizing", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{InstanceStorePolicy: lo.ToPtr(v1.InstanceStorePolicyRAID0)}}
		bdms := al2023.DefaultBlockDeviceMappings()
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests30Gi), al2023, bdms)
		if aws.ToString(got[0].EBS.VolumeSize) != "20Gi" {
			t.Fatalf("expected default 20Gi with RAID0, got %s", aws.ToString(got[0].EBS.VolumeSize))
		}
	})

	t.Run("caps at the EBS volume type maximum", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{BlockDeviceMappings: []*v1.BlockDeviceMapping{
			{DeviceName: aws.String("/dev/xvda"), EBS: &v1.BlockDevice{VolumeType: aws.String("gp2")}},
		}}}
		requests := corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("20000Gi")}
		got := ResolveEphemeralStorageBlockDeviceMappings(ctx, nodeClass, testNodeClaim(requests), al2023, nodeClass.Spec.BlockDeviceMappings)
		if aws.ToString(got[0].EBS.VolumeSize) != "16384Gi" {
			t.Fatalf("expected gp2 max 16384Gi, got %s", aws.ToString(got[0].EBS.VolumeSize))
		}
	})

	t.Run("missing options in context is a no-op", func(t *testing.T) {
		nodeClass := &v1.EC2NodeClass{}
		bdms := al2023.DefaultBlockDeviceMappings()
		got := ResolveEphemeralStorageBlockDeviceMappings(context.Background(), nodeClass, testNodeClaim(requests30Gi), al2023, bdms)
		if aws.ToString(got[0].EBS.VolumeSize) != "20Gi" {
			t.Fatalf("expected default 20Gi without options, got %s", aws.ToString(got[0].EBS.VolumeSize))
		}
	})
}
