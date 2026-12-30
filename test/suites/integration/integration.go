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
	_ "embed"

	"github.com/samber/lo"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/aws"
)

//go:embed testdata/amd_driver_input.sh
var amdDriverInput string

var Env *aws.Environment
var NodeClass *v1.EC2NodeClass
var NodePool *karpv1.NodePool

// Status specs compare against Env discovery, which uses explicit IDs when an
// importer supplies them. Keep discovery tags for resources without overrides.
func useResourceIDSelectors(nodeClass *v1.EC2NodeClass, env *aws.Environment) {
	if len(env.SubnetIDs) > 0 {
		nodeClass.Spec.SubnetSelectorTerms = lo.Map(env.SubnetIDs, func(id string, _ int) v1.SubnetSelectorTerm {
			return v1.SubnetSelectorTerm{ID: id}
		})
	}
	if len(env.SecurityGroupIDs) > 0 {
		nodeClass.Spec.SecurityGroupSelectorTerms = lo.Map(env.SecurityGroupIDs, func(id string, _ int) v1.SecurityGroupSelectorTerm {
			return v1.SecurityGroupSelectorTerm{ID: id}
		})
	}
}

func RegisterTests() bool {
	registerAwsMetadata()
	registerBlockDeviceMappings()
	registerCapacitybuffer()
	registerCni()
	registerConnectionTracking()
	registerExtendedResources()
	registerHash()
	registerInstanceProfile()
	registerKubeletConfig()
	registerLaunchTemplate()
	registerNitroEnclaves()
	registerMetrics()
	registerNetworkInterface()
	registerNodeclass()
	registerSecurityGroup()
	registerSubnet()
	registerTags()
	registerValidation()
	return true
}
