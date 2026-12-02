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

package cloudprovider_test

import (
	"github.com/awslabs/operatorpkg/object"
	opstatus "github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/state/informer"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Labels", func() {
	var nodeClass *v1.EC2NodeClass
	var nodePool *karpv1.NodePool
	BeforeEach(func() {
		nodeClass = test.EC2NodeClass()
		nodePool = coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{
			NodeClassRef: &karpv1.NodeClassReference{
				Group: object.GVK(nodeClass).Group,
				Kind:  object.GVK(nodeClass).Kind,
				Name:  nodeClass.Name,
			},
		}}}})
	})
	// applyReady applies each EC2NodeClass as Ready, test.EC2NodeClass already resolves its status, and hydrates the
	// caches instance types are listed from.
	applyReady := func(nodeClasses ...*v1.EC2NodeClass) {
		for _, nc := range nodeClasses {
			nc.StatusConditions().SetTrue(opstatus.ConditionReady)
			ExpectApplied(ctx, env.Client, nc)
			_, err := awsEnv.SubnetProvider.List(ctx, nc)
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
	}

	Context("NodeClass label", func() {
		// Regression test for kubernetes-sigs/karpenter#3422: pods selecting the NodeClass label used to fail
		// validation, because the label wasn't well-known.
		It("should schedule a pod that selects an EC2NodeClass onto a NodePool that references it, and no other", func() {
			// The other NodePool is preferred by weight, so the pod lands on nodePool only because of its selector.
			otherNodeClass := test.EC2NodeClass()
			otherNodePool := coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{
				Weight: lo.ToPtr[int32](100),
				Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{
					NodeClassRef: &karpv1.NodeClassReference{
						Group: object.GVK(otherNodeClass).Group,
						Kind:  object.GVK(otherNodeClass).Kind,
						Name:  otherNodeClass.Name,
					},
				}},
			}})
			applyReady(nodeClass, otherNodeClass)
			ExpectApplied(ctx, env.Client, nodePool, otherNodePool)

			// Control: without the selector, a pod lands on the preferred NodePool.
			preferred := coretest.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, preferred)
			Expect(ExpectScheduled(ctx, env.Client, preferred).Labels).To(HaveKeyWithValue(karpv1.NodePoolLabelKey, otherNodePool.Name))

			selecting := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{v1.LabelNodeClass: nodeClass.Name}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, selecting)
			node := ExpectScheduled(ctx, env.Client, selecting)
			Expect(node.Labels).To(HaveKeyWithValue(karpv1.NodePoolLabelKey, nodePool.Name))
			Expect(node.Labels).To(HaveKeyWithValue(v1.LabelNodeClass, nodeClass.Name))
		})
	})

	// OSS Karpenter can run next to EKS Auto Mode. Pods have no owner, so every binary validates every pod; this one
	// accepts eks.amazonaws.com keys on them, as admission does, and leaves the outcome to scheduling.
	Context("Co-installation with EKS", func() {
		const eksKey = "eks.amazonaws.com/compute-type"
		It("should accept a pod that requires an eks.amazonaws.com label, and launch nothing for it", func() {
			applyReady(nodeClass)
			ExpectApplied(ctx, env.Client, nodePool)
			pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{eksKey: "auto"}})
			Expect(prov.Validate(ctx, pod)).To(Succeed())
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(ExpectNodeClaims(ctx, env.Client)).To(BeEmpty())
		})
		It("should schedule a pod that requires an eks.amazonaws.com label onto an existing node that has it", func() {
			applyReady(nodeClass)
			ExpectApplied(ctx, env.Client, nodePool)
			node := coretest.Node(coretest.NodeOptions{
				ObjectMeta:  metav1.ObjectMeta{Labels: map[string]string{eksKey: "auto"}},
				Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10"), corev1.ResourceMemory: resource.MustParse("10Gi"), corev1.ResourcePods: resource.MustParse("110")},
			})
			ExpectApplied(ctx, env.Client, node)
			ExpectMakeNodesInitialized(ctx, env.Client, fakeClock, node)
			ExpectReconcileSucceeded(ctx, informer.NewNodeController(env.Client, cluster), client.ObjectKeyFromObject(node))
			pod := coretest.UnschedulablePod(coretest.PodOptions{NodeSelector: map[string]string{eksKey: "auto"}})
			Expect(prov.Validate(ctx, pod)).To(Succeed())
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(ExpectScheduled(ctx, env.Client, pod).Name).To(Equal(node.Name))
			Expect(ExpectNodeClaims(ctx, env.Client)).To(BeEmpty())
		})
		It("should provision a pod that avoids an eks.amazonaws.com label", func() {
			applyReady(nodeClass)
			ExpectApplied(ctx, env.Client, nodePool)
			pod := coretest.UnschedulablePod(coretest.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
				{Key: eksKey, Operator: corev1.NodeSelectorOpDoesNotExist},
			}})
			Expect(prov.Validate(ctx, pod)).To(Succeed())
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
		})
	})
})
