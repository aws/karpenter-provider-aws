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

package integration

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/aws"
)

func TestUseResourceIDSelectors(t *testing.T) {
	subnetTags := []v1.SubnetSelectorTerm{{Tags: map[string]string{"karpenter.sh/discovery": "test-cluster"}}}
	groupTags := []v1.SecurityGroupSelectorTerm{{Tags: map[string]string{"karpenter.sh/discovery": "test-cluster"}}}
	subnetIDs := []v1.SubnetSelectorTerm{{ID: "subnet-1"}, {ID: "subnet-2"}}
	groupIDs := []v1.SecurityGroupSelectorTerm{{ID: "sg-1"}, {ID: "sg-2"}}

	for _, tc := range []struct {
		name                string
		subnetIDs, groupIDs []string
		wantSubnets         []v1.SubnetSelectorTerm
		wantGroups          []v1.SecurityGroupSelectorTerm
	}{
		{name: "tag defaults", wantSubnets: subnetTags, wantGroups: groupTags},
		{name: "subnet override only", subnetIDs: []string{"subnet-1", "subnet-2"}, wantSubnets: subnetIDs, wantGroups: groupTags},
		{name: "security group override only", groupIDs: []string{"sg-1", "sg-2"}, wantSubnets: subnetTags, wantGroups: groupIDs},
		{name: "both overrides", subnetIDs: []string{"subnet-1", "subnet-2"}, groupIDs: []string{"sg-1", "sg-2"}, wantSubnets: subnetIDs, wantGroups: groupIDs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodeClass := &v1.EC2NodeClass{
				Spec: v1.EC2NodeClassSpec{
					SubnetSelectorTerms:        subnetTags,
					SecurityGroupSelectorTerms: groupTags,
				},
			}
			useResourceIDSelectors(nodeClass, &aws.Environment{SubnetIDs: tc.subnetIDs, SecurityGroupIDs: tc.groupIDs})
			if diff := cmp.Diff(tc.wantSubnets, nodeClass.Spec.SubnetSelectorTerms); diff != "" {
				t.Errorf("subnet selector terms differ (-want +got): %s", diff)
			}
			if diff := cmp.Diff(tc.wantGroups, nodeClass.Spec.SecurityGroupSelectorTerms); diff != "" {
				t.Errorf("security group selector terms differ (-want +got): %s", diff)
			}
		})
	}
}
