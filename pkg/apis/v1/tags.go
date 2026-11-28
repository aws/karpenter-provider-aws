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
)

// TagKeys are the keys of the tags Karpenter puts on the EC2 resources it creates and looks them up by, and the
// prefix of its launch template names. Tags aren't labels, so they aren't part of the label registry.
// +k8s:deepcopy-gen=false
type TagKeys struct {
	NodePool, NodeClass, NodeClaim, EKSClusterName, LaunchTemplateNamePrefix string
}

const (
	defaultNodePoolTagKey           = "karpenter.sh/nodepool"
	defaultNodeClassTagKey          = "karpenter.k8s.aws/ec2nodeclass"
	defaultNodeClaimTagKey          = "karpenter.sh/nodeclaim"
	defaultEKSClusterNameTagKey     = "eks:eks-cluster-name"
	defaultLaunchTemplateNamePrefix = "karpenter.k8s.aws"
)

// The tag-key vars hold DefaultTagKeys until Register writes a binary's own. They aren't derived from label vars: a tag
// key and a label key may be equal upstream and differ in a downstream build.
var (
	NodePoolTagKey           = defaultNodePoolTagKey
	NodeClassTagKey          = defaultNodeClassTagKey
	NodeClaimTagKey          = defaultNodeClaimTagKey
	EKSClusterNameTagKey     = defaultEKSClusterNameTagKey
	LaunchTemplateNamePrefix = defaultLaunchTemplateNamePrefix
)

// DefaultTagKeys returns the AWS provider's tag keys.
func DefaultTagKeys() TagKeys {
	return TagKeys{
		NodePool:                 defaultNodePoolTagKey,
		NodeClass:                defaultNodeClassTagKey,
		NodeClaim:                defaultNodeClaimTagKey,
		EKSClusterName:           defaultEKSClusterNameTagKey,
		LaunchTemplateNamePrefix: defaultLaunchTemplateNamePrefix,
	}
}

func registerTagKeys(k TagKeys) {
	NodePoolTagKey = k.NodePool
	NodeClassTagKey = k.NodeClass
	NodeClaimTagKey = k.NodeClaim
	EKSClusterNameTagKey = k.EKSClusterName
	LaunchTemplateNamePrefix = k.LaunchTemplateNamePrefix
}

// RestrictedTagPatterns returns the patterns of the tag keys an EC2NodeClass may not set. It's computed from the
// tag-key vars on each call, so it follows the registered tag keys.
func RestrictedTagPatterns() []*regexp.Regexp {
	return []*regexp.Regexp{
		// Adheres to cluster name pattern matching as specified in the API spec
		// https://docs.aws.amazon.com/eks/latest/APIReference/API_CreateCluster.html
		regexp.MustCompile(`^kubernetes\.io/cluster/[0-9A-Za-z][A-Za-z0-9\-_]*$`),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(NodePoolTagKey))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(EKSClusterNameTagKey))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(NodeClassTagKey))),
		regexp.MustCompile(fmt.Sprintf("^%s$", regexp.QuoteMeta(NodeClaimTagKey))),
	}
}
