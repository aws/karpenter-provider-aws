//go:build test_performance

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

package amifamily_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	corecloudfake "sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	kubeletcel "github.com/aws/karpenter-provider-aws/pkg/cel"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/test"
)

// BenchmarkResolve resolves launch templates for instance types that all share one launch template, so the
// per-instance-type cost of computing the grouping key dominates.
func BenchmarkResolve(b *testing.B) {
	ctx := coreoptions.ToContext(context.Background(), coretest.Options())
	ctx = options.ToContext(ctx, test.Options())
	resolver := amifamily.NewDefaultResolver(fake.DefaultRegion, nil, lo.Must(kubeletcel.NewEnvironment()))
	instanceTypes := lo.Times(500, func(i int) *corecloudprovider.InstanceType {
		return corecloudfake.NewInstanceType(fmt.Sprintf("fake-it-%d", i))
	})
	for _, tc := range []struct {
		name                string
		blockDeviceMappings []*v1.BlockDeviceMapping
	}{
		{name: "no-bdm"},
		{name: "static-bdm", blockDeviceMappings: []*v1.BlockDeviceMapping{
			{DeviceName: aws.String("/dev/xvda"), RootVolume: true, EBS: &v1.BlockDevice{VolumeSize: aws.String("100Gi"), VolumeType: aws.String("gp3")}},
			{DeviceName: aws.String("/dev/xvdb"), EBS: &v1.BlockDevice{VolumeSize: aws.String("200Gi"), VolumeType: aws.String("gp3")}},
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			nodeClass := test.EC2NodeClass()
			nodeClass.Spec.BlockDeviceMappings = tc.blockDeviceMappings
			nodeClaim := coretest.NodeClaim()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := resolver.Resolve(ctx, nodeClass, nodeClaim, instanceTypes, karpv1.CapacityTypeOnDemand, string(ec2types.TenancyDefault), &amifamily.Options{ClusterName: "test"}, "", 0); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
