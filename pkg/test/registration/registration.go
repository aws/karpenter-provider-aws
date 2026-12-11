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

	"github.com/onsi/ginkgo/v2"
	"github.com/samber/lo"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/labels"
	"sigs.k8s.io/karpenter/pkg/labels/labelstest"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

// Register is v1.Register for tests. tb's cleanup restores the label registry, the bound vars and the tag-key vars,
// and removes the reserved capacity labels it added. With Ginkgo, pass GinkgoTB().
func Register(tb testing.TB, opts []labels.Option, tagKeys v1.TagKeys) {
	tb.Helper()
	savedTagKeys := CurrentTagKeys()
	savedReserved := cloudprovider.ReservedCapacityLabels.Clone()
	tb.Cleanup(func() {
		setTagKeys(savedTagKeys)
		cloudprovider.ReservedCapacityLabels.Delete(cloudprovider.ReservedCapacityLabels.Difference(savedReserved).UnsortedList()...)
	})
	// Isolate clears the registry and restores it and the bound vars on tb's cleanup, so v1.Register registers opts
	// the way a binary does.
	labelstest.Isolate(tb)
	if err := v1.Register(opts, tagKeys); err != nil {
		tb.Fatalf("registering label options and tag keys: %v", err)
	}
}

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

// OnDemandClassCapacityTypes registers capacityTypes as additional on-demand class capacity types for the current
// spec: the AWS label options with capacityTypes added to the capacity type's known values, which a resolver's
// capacity types must match, and a capacity type resolver that maps each of them to the on-demand class. Both are
// undone on the spec's cleanup.
func OnDemandClassCapacityTypes(capacityTypes ...string) {
	opts := v1.LabelOptions()
	for i := range opts {
		if opts[i].Key == karpv1.CapacityTypeLabelKey {
			opts[i].KnownValues = append(opts[i].KnownValues, capacityTypes...)
		}
	}
	labelstest.Register(ginkgo.GinkgoTB(), opts...)
	classes := cloudprovider.CapacityTypeClasses{}
	for _, capacityType := range capacityTypes {
		classes[capacityType] = cloudprovider.CapacityTypeClassOnDemand
	}
	lo.Must0(cloudprovider.SetCapacityTypeClassResolver(cloudprovider.DefaultCapacityTypeClasses.With(classes)))
	ginkgo.DeferCleanup(coretest.ResetCapacityTypeClasses)
}
