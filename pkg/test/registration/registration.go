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

// Package registration sets the AWS label policy and tag keys in tests and undoes it afterwards. It imports no
// provider packages, so their internal tests can use it.
package registration

import (
	"testing"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

// CurrentTagKeys returns the values the tag-key vars hold.
func CurrentTagKeys() v1.TagKeys {
	return v1.TagKeys{NodePool: v1.NodePoolTagKey, NodeClass: v1.NodeClassTagKey, NodeClaim: v1.NodeClaimTagKey,
		EKSClusterName: v1.EKSClusterNameTagKey, LaunchTemplateNamePrefix: v1.LaunchTemplateNamePrefix}
}

// SetTagKeys writes k into the tag-key vars, and tb's cleanup restores the values they held. With Ginkgo, pass
// GinkgoTB().
func SetTagKeys(tb testing.TB, k v1.TagKeys) {
	tb.Helper()
	saved := CurrentTagKeys()
	tb.Cleanup(func() { setTagKeys(saved) })
	setTagKeys(k)
}

func setTagKeys(k v1.TagKeys) {
	v1.NodePoolTagKey, v1.NodeClassTagKey, v1.NodeClaimTagKey = k.NodePool, k.NodeClass, k.NodeClaim
	v1.EKSClusterNameTagKey, v1.LaunchTemplateNamePrefix = k.EKSClusterName, k.LaunchTemplateNamePrefix
}
