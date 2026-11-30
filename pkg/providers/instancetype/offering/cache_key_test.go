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

package offering

import (
	"context"
	"testing"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype/compatibility"
)

// The cache key reduces NodeClass compatibility inputs to the bits that matter. If two NodeClasses
// get the same key, compatibility must agree for every instance type, or a compatibility check reads
// a NodeClass input the key does not cover.
func TestCacheKeyCoversCompatibilityInputs(t *testing.T) {
	out, err := fake.NewEC2API().DescribeInstanceTypes(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	infos := append(out.InstanceTypes, ec2types.InstanceTypeInfo{InstanceType: "a1.large"})

	mutations := map[string]func(*v1.EC2NodeClass){
		"default":             func(*v1.EC2NodeClass) {},
		"connection tracking": func(nc *v1.EC2NodeClass) { nc.Spec.ConnectionTracking = &v1.ConnectionTracking{} },
		"enclaves enabled":    func(nc *v1.EC2NodeClass) { nc.Spec.EnclaveOptions = &v1.EnclaveOptions{Enabled: true} },
		"enclaves disabled":   func(nc *v1.EC2NodeClass) { nc.Spec.EnclaveOptions = &v1.EnclaveOptions{Enabled: false} },
		"nested virt enabled": func(nc *v1.EC2NodeClass) {
			nc.Spec.CPUOptions = &v1.CPUOptions{NestedVirtualization: lo.ToPtr("enabled")}
		},
		"nested virt disabled": func(nc *v1.EC2NodeClass) {
			nc.Spec.CPUOptions = &v1.CPUOptions{NestedVirtualization: lo.ToPtr("disabled")}
		},
		"second network card": func(nc *v1.EC2NodeClass) { nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{{NetworkCardIndex: 1}} },
	}
	type variant struct {
		name      string
		nodeClass *v1.EC2NodeClass
	}
	byKey := map[string]variant{}
	for _, family := range []string{
		v1.AMIFamilyAL2, v1.AMIFamilyAL2023, v1.AMIFamilyBottlerocket, v1.AMIFamilyUbuntu,
		v1.AMIFamilyWindows2019, v1.AMIFamilyWindows2022, v1.AMIFamilyWindows2025, v1.AMIFamilyCustom,
	} {
		for name, mutate := range mutations {
			nc := &v1.EC2NodeClass{}
			nc.Spec.AMIFamily = lo.ToPtr(family)
			mutate(nc)
			v := variant{name: family + "/" + name, nodeClass: nc}
			key := newCacheKeyBuilder(nc, nil, sets.New[string](), nil).baseSuffix
			first, ok := byKey[key]
			if !ok {
				byKey[key] = v
				continue
			}
			for _, info := range infos {
				if compatibility.IsCompatibleWithNodeClass(info, first.nodeClass, nil) != compatibility.IsCompatibleWithNodeClass(info, v.nodeClass, nil) {
					t.Errorf("%s and %s share a cache key but disagree on %s", first.name, v.name, info.InstanceType)
				}
			}
		}
	}
}
