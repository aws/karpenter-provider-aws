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

// Package rootvolume covers in-place AMI drift on EC2: amiDriftAction ReplaceRootVolume with the ReplaceRootVolume AWS
// feature gate. Core's provider-neutral reboot lifecycle specs cover rollout and budgets; these add what only EC2 can
// show: the instance, its image and volumes, and the replace root volume tasks Karpenter creates.
package rootvolume

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/pkg/utils/resources"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/aws"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var Env *aws.Environment
var NodeClass *v1.EC2NodeClass
var NodePool *karpv1.NodePool

// previousAMI is what nodes launch with and targetAMI is what drift moves them to: two patches of the same AMI family
// and Kubernetes minor, so AMI drift is the only drift.
var previousAMI, targetAMI string

// imageIDPatchTimeout bounds how long status.imageID can lag a succeeded reboot
const imageIDPatchTimeout = 5 * time.Minute

const (
	awsFeatureGatesEnv  = "AWS_FEATURE_GATES"
	coreFeatureGatesEnv = "FEATURE_GATES"
)

// ExpectReplaceRootVolumeGate sets the ReplaceRootVolume AWS feature gate, keeping the other gates, and returns a
// function that restores the previous setting. It leaves the controller alone when the gate already has the value.
func ExpectReplaceRootVolumeGate(enabled bool) (restore func()) {
	GinkgoHelper()
	return expectFeatureGate(awsFeatureGatesEnv, "ReplaceRootVolume", enabled, func(value string) bool {
		gates, err := options.ParseFeatureGates(value)
		Expect(err).ToNot(HaveOccurred())
		return gates.ReplaceRootVolume
	})
}

// ExpectInPlaceDriftGate sets core's InPlaceDrift feature gate, which root volume replacement also requires, keeping
// the other gates, and returns a function that restores the previous setting.
func ExpectInPlaceDriftGate(enabled bool) (restore func()) {
	GinkgoHelper()
	return expectFeatureGate(coreFeatureGatesEnv, "InPlaceDrift", enabled, func(value string) bool {
		// The last occurrence wins, and the gate is off by default
		on := false
		for _, kv := range strings.Split(value, ",") {
			if k, v, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && k == "InPlaceDrift" {
				on = v == "true"
			}
		}
		return on
	})
}

func expectFeatureGate(envName, gate string, enabled bool, isEnabled func(value string) bool) (restore func()) {
	GinkgoHelper()
	current, found := lo.Find(Env.ExpectSettings(), func(v corev1.EnvVar) bool { return v.Name == envName })
	if isEnabled(current.Value) == enabled {
		return func() {}
	}
	// A later key wins when the controller parses the gates, so appending overrides an earlier value
	Env.ExpectSettingsOverridden(corev1.EnvVar{Name: envName, Value: strings.Join(lo.Compact([]string{current.Value, fmt.Sprintf("%s=%t", gate, enabled)}), ",")})
	return func() {
		GinkgoHelper()
		if found {
			Env.ExpectSettingsOverridden(current)
		} else {
			Env.ExpectSettingsRemoved(corev1.EnvVar{Name: envName})
		}
	}
}

func RegisterTests() bool {
	return Describe("RootVolume", Label("needs:replace-root-volume"), func() {
		BeforeEach(func() {
			previousAMI, targetAMI = Env.GetPreviousPatchAMI("al2023")
			NodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceRootVolume)
			NodeClass.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyAL2023)
			NodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: previousAMI}}
			// The AMIs are x86_64. Nitro also rules out .metal instances, which can't have their root volume replaced in place.
			NodePool.Spec.Template.Spec.Requirements = append(NodePool.Spec.Template.Spec.Requirements,
				karpv1.NodeSelectorRequirementWithMinValues{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
				karpv1.NodeSelectorRequirementWithMinValues{Key: v1.LabelInstanceHypervisor, Operator: corev1.NodeSelectorOpIn, Values: []string{"nitro"}},
			)
		})

		DescribeTable("should resolve drift in-place", func(e inPlaceEntry) {
			useInstanceStoreAndDataVolume()
			configurePool(e.static, e.nodes, e.budget, e.atNodeLimit)
			// One pod per node, with nowhere else to go
			dep, selector := spreadDeployment("rootvolume-in-place", e.nodes)
			Env.ExpectCreated(NodeClass, NodePool, dep)
			Env.EventuallyExpectHealthyPodCount(selector, e.nodes)
			before := expectPool(e.nodes)

			By("writing markers to instance store and to the data volume on every node")
			marker := fmt.Sprintf("rootvolume-%s", rand.String(12))
			runMarkerPods(before, "rootvolume-write", marker, writeMarkersScript)

			peakRebooting := expectRollout(before, e.budget, true, lo.Ternary(e.static, time.Hour, 30*time.Minute))
			Expect(peakRebooting).To(BeNumerically(">=", e.minConcurrentReboots), "expected %d NodeClaims rebooting at once", e.minConcurrentReboots)

			By("checking the instances and their new root volumes")
			expectSwappedInstances(before)
			eventuallyExpectRootsReleased(before, true)
			expectOneTaskPerInstance(before.instanceIDs())
			Eventually(func(g Gomega) {
				g.Expect(Env.Client.Get(Env, client.ObjectKeyFromObject(NodeClass), NodeClass)).To(Succeed())
				g.Expect(NodeClass.StatusConditions().IsTrue(v1.ConditionTypeInPlaceUpgradeAuthorized)).To(BeTrue(),
					"%s is %v", v1.ConditionTypeInPlaceUpgradeAuthorized, NodeClass.StatusConditions().Get(v1.ConditionTypeInPlaceUpgradeAuthorized))
				ami, ok := lo.Find(NodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == targetAMI })
				g.Expect(ok).To(BeTrue(), "AMI %s isn't in status.amis", targetAMI)
				g.Expect(ami.InPlaceUpgrade).ToNot(BeNil(), "AMI %s has no inPlaceUpgrade status", targetAMI)
				g.Expect(ami.InPlaceUpgrade.Supported).To(BeTrue(), "AMI %s isn't supported in place: %s %s", targetAMI, ami.InPlaceUpgrade.Reason, ami.InPlaceUpgrade.Message)
			}).Should(Succeed())
			Env.EventuallyExpectHealthyPodCount(selector, e.nodes)

			By("reading the markers back on every node")
			runMarkerPods(before, "rootvolume-read", marker, readMarkersScript)
		},
			Entry("on a dynamic NodePool", inPlaceEntry{nodes: 1, budget: 1, minConcurrentReboots: 1}),
			Entry("on a static NodePool, two nodes at a time", inPlaceEntry{static: true, nodes: 3, budget: 2, minConcurrentReboots: 2}),
			Entry("on a static NodePool at limits.nodes", Label("slow"), inPlaceEntry{static: true, nodes: 3, budget: 1, atNodeLimit: true, minConcurrentReboots: 1}),
		)

		DescribeTable("should resolve drift via replace", func(e replaceEntry) {
			const nodes, budget = 2, 1
			configurePool(false, nodes, budget, false)
			alsoChange := e.setup()
			dep, selector := spreadDeployment("rootvolume-replace", nodes)
			Env.ExpectCreated(NodeClass, NodePool, dep)
			Env.EventuallyExpectHealthyPodCount(selector, nodes)
			before := expectPool(nodes)
			// An EC2NodeClass event and status don't wait for drift, so they're checked before drift is triggered
			if e.inactive {
				Expect(Env.EventuallyExpectEvent(NodeClass, "InPlaceUpgradeInactive").Type).To(Equal(corev1.EventTypeWarning))
			}
			if e.noInPlaceUpgradeStatus {
				expectNoInPlaceUpgradeStatus()
			}

			alsoChange()
			expectRollout(before, budget, false, 45*time.Minute)
			Env.EventuallyExpectHealthyPodCount(selector, nodes)

			if e.fallback != "" {
				for _, nc := range before.nodeClaims {
					Env.EventuallyExpectEvent(nc, "InPlaceUpgradeFallback", ": "+e.fallback)
				}
			}
			if e.noInPlaceUpgradeStatus {
				expectNoInPlaceUpgradeStatus()
			}
			Expect(Env.GetReplaceRootVolumeTasks(before.instanceIDs()...)).To(BeEmpty())
			eventuallyExpectRootsReleased(before, false)
		},
			Entry("when the AMI and security groups drift together", replaceEntry{setup: ineligibleSecurityGroup, fallback: cloudprovider.InPlaceGateNotAMIOnly}),
			Entry("when the target AMI's boot mode doesn't match the instance", replaceEntry{fallback: rootvolume.ReasonBootMode, setup: func() func() {
				// The uefi-preferred previous AMI boots these types, which support both modes, in UEFI. A swap keeps the
				// instance's boot mode, so EC2 refuses a target that requires legacy-bios, and the replacements boot it.
				coretest.ReplaceRequirements(NodePool, karpv1.NodeSelectorRequirementWithMinValues{
					Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"c5.large", "m5.large"},
				})
				targetAMI = Env.ExpectLegacyBIOSCopy(targetAMI)
				return func() {}
			}}),
			Entry("when amiDriftAction is ReplaceNode", replaceEntry{noInPlaceUpgradeStatus: true, setup: func() func() {
				NodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
				return func() {}
			}}),
			Entry("when the ReplaceRootVolume gate is off", replaceEntry{inactive: true, noInPlaceUpgradeStatus: true, setup: func() func() {
				// AfterEach restores the settings BeforeEach saw, which have the gate on
				ExpectReplaceRootVolumeGate(false)
				return func() {}
			}}),
		)

		// Only the EC2NodeClass is created, so nothing launches the AMI: the account isn't subscribed to it
		It("should report a Marketplace AMI as unsupported", func() {
			ami := Env.GetMarketplaceAMI()
			NodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: ami}}
			Env.ExpectCreated(NodeClass)
			Eventually(func(g Gomega) {
				g.Expect(Env.Client.Get(Env, client.ObjectKeyFromObject(NodeClass), NodeClass)).To(Succeed())
				status, ok := lo.Find(NodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == ami })
				g.Expect(ok).To(BeTrue(), "AMI %s isn't in status.amis", ami)
				g.Expect(status.InPlaceUpgrade).To(HaveValue(Equal(v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonProductCodes})))
			}).Should(Succeed())
			Env.ExpectNodeClaimCount("==", 0)
		})

		// Kept apart from the in-place table so a tagging failure doesn't hide the other checks
		It("should tag the new root volume", func() {
			NodeClass.Spec.Tags = lo.Assign(NodeClass.Spec.Tags, map[string]string{"rootvolume-e2e": "tagged"})
			dep, selector := spreadDeployment("rootvolume-tags", 1)
			Env.ExpectCreated(NodeClass, NodePool, dep)
			Env.EventuallyExpectHealthyPodCount(selector, 1)
			before := expectPool(1)
			instance := before.instances[before.nodeClaims[0].Name]
			expected := lo.Assign(NodeClass.Spec.Tags, map[string]string{
				karpv1.NodePoolLabelKey: NodePool.Name,
				v1.LabelNodeClass:       NodeClass.Name,
				v1.EKSClusterNameTagKey: Env.ClusterName,
				fmt.Sprintf("kubernetes.io/cluster/%s", Env.ClusterName): "owned",
			})
			expectedTags := lo.MapToSlice(expected, func(k, v string) ec2types.Tag { return ec2types.Tag{Key: awssdk.String(k), Value: awssdk.String(v)} })
			// The launch tags the original root, so a missing tag on the new root comes from the swap
			Expect(Env.GetVolume(aws.RootVolumeID(instance)).Tags).To(ContainElements(expectedTags))

			expectRollout(before, 1, true, 30*time.Minute)

			newRoot := aws.RootVolumeID(Env.GetInstanceByID(awssdk.ToString(instance.InstanceId)))
			Expect(newRoot).ToNot(Equal(aws.RootVolumeID(instance)))
			newTags := Env.GetVolume(newRoot).Tags
			Expect(newTags).To(ContainElements(expectedTags))
			Expect(newTags).ToNot(ContainElement(HaveField("Key", HaveValue(Equal(rootvolume.TokenTagKey)))), "the task's token tag was copied to the new root")
		})
	})
}

type inPlaceEntry struct {
	static bool
	nodes  int
	budget int
	// atNodeLimit sets limits.nodes to the replicas, so a replacement couldn't launch without terminating first
	atNodeLimit bool
	// minConcurrentReboots is the fewest NodeClaims that must be seen rebooting at once
	minConcurrentReboots int
}

type replaceEntry struct {
	// setup runs before the pool is created and returns what to change along with the AMI
	setup func() (alsoChange func())
	// fallback is the cause expected in an InPlaceUpgradeFallback event on each original NodeClaim
	fallback string
	// inactive expects a Warning InPlaceUpgradeInactive event on the EC2NodeClass
	inactive bool
	// noInPlaceUpgradeStatus expects status.amis[].inPlaceUpgrade to be absent
	noInPlaceUpgradeStatus bool
}

const (
	// instanceStoreMount is where AL2023's nodeadm mounts the RAID0 array of instance store volumes
	instanceStoreMount = "/mnt/k8s-disks/0"
	dataDeviceName     = "/dev/xvdb"
)

// useInstanceStoreAndDataVolume launches m6id.large with RAID0 instance store, an explicit root and a data volume.
func useInstanceStoreAndDataVolume() {
	coretest.ReplaceRequirements(NodePool, karpv1.NodeSelectorRequirementWithMinValues{
		Key:      corev1.LabelInstanceTypeStable,
		Operator: corev1.NodeSelectorOpIn,
		Values:   []string{"m6id.large"},
	})
	NodeClass.Spec.InstanceStorePolicy = lo.ToPtr(v1.InstanceStorePolicyRAID0)
	gp3 := func(size string) *v1.BlockDevice {
		return &v1.BlockDevice{VolumeSize: awssdk.String(size), VolumeType: awssdk.String(string(ec2types.VolumeTypeGp3)),
			Encrypted: awssdk.Bool(true), DeleteOnTermination: awssdk.Bool(true)}
	}
	// The root is larger than the AMI's snapshot, so a new root sized from the snapshot shows up
	NodeClass.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{
		{DeviceName: awssdk.String("/dev/xvda"), RootVolume: true, EBS: gp3("30Gi")},
		{DeviceName: awssdk.String(dataDeviceName), EBS: gp3("10Gi")},
	}
}

// configurePool sets a Drifted budget and, for a static NodePool, the replicas and limits.
func configurePool(static bool, nodes, budget int, atNodeLimit bool) {
	NodePool.Spec.Disruption.Budgets = []karpv1.Budget{{Nodes: strconv.Itoa(budget), Reasons: []karpv1.DisruptionReason{karpv1.DisruptionReasonDrifted}}}
	if !static {
		return
	}
	NodePool.Spec.Replicas = lo.ToPtr(int64(nodes))
	NodePool.Spec.Weight = nil
	// Static NodePools only support limits.nodes
	NodePool.Spec.Limits = nil
	if atNodeLimit {
		NodePool.Spec.Limits = karpv1.Limits{resources.Node: resource.MustParse(strconv.Itoa(nodes))}
	}
}

// spreadDeployment returns a deployment of n pods with one pod per node.
func spreadDeployment(name string, n int) (*appsv1.Deployment, labels.Selector) {
	podLabels := map[string]string{"app": name}
	dep := coretest.Deployment(coretest.DeploymentOptions{
		Replicas: int32(n), //nolint:gosec
		PodOptions: coretest.PodOptions{
			ObjectMeta:                    metav1.ObjectMeta{Labels: podLabels},
			TerminationGracePeriodSeconds: lo.ToPtr[int64](0),
			PodAntiRequirements: []corev1.PodAffinityTerm{{
				TopologyKey:   corev1.LabelHostname,
				LabelSelector: &metav1.LabelSelector{MatchLabels: podLabels},
			}},
		},
	})
	return dep, labels.SelectorFromSet(podLabels)
}

// pool is the NodePool's NodeClaims, and their instances by NodeClaim name, before drift is triggered.
type pool struct {
	nodeClaims []*karpv1.NodeClaim
	instances  map[string]ec2types.Instance
}

func (p pool) instanceIDs() []string {
	return lo.MapToSlice(p.instances, func(_ string, i ec2types.Instance) string { return awssdk.ToString(i.InstanceId) })
}

// expectPool waits for n initialized nodes and returns the NodePool's NodeClaims, which all run previousAMI.
func expectPool(n int) pool {
	GinkgoHelper()
	Env.EventuallyExpectInitializedNodeCount("==", n)
	nodeClaims := Env.EventuallyExpectCreatedNodeClaimCount("==", n)
	p := pool{nodeClaims: nodeClaims, instances: map[string]ec2types.Instance{}}
	for _, nc := range nodeClaims {
		instance := Env.GetInstanceByID(Env.ExpectParsedProviderID(nc.Status.ProviderID))
		Expect(awssdk.ToString(instance.ImageId)).To(Equal(previousAMI))
		p.instances[nc.Name] = instance
	}
	// A swap that fails to delete the replaced root leaves it available and untagged by Karpenter's cleanup, so a
	// failing spec doesn't leak it
	roots := lo.MapToSlice(p.instances, func(_ string, i ec2types.Instance) string { return aws.RootVolumeID(i) })
	DeferCleanup(func() {
		for _, id := range roots {
			if volume, ok := Env.GetVolumeIfExists(id); ok && volume.State == ec2types.VolumeStateAvailable {
				_, err := Env.EC2API.DeleteVolume(Env.Context, &ec2.DeleteVolumeInput{VolumeId: awssdk.String(id)})
				Expect(err).ToNot(HaveOccurred())
			}
		}
	})
	return p
}

// expectRollout moves the AMI selector to targetAMI and polls the NodePool every 2s until every NodeClaim is swapped in
// place or replaced, and returns the most seen rebooting at once. It stops as soon as the pool has more NodeClaims than
// its replicas (in place) or replicas plus budget (replace); or more than budget nodes are disrupting (rebooting,
// deleting or tainted disrupted) or unavailable (not initialized, rebooting or deleting, or missing from the replicas);
// or, on replace, a replace root volume task exists for any instance seen; or, in place, a NodeClaim is being deleted or
// its reboot failed, or as expectSwapped stops.
func expectRollout(before pool, budget int, inPlace bool, timeout time.Duration) (peakRebooting int) {
	GinkgoHelper()
	By("moving the AMI selector to the target AMI")
	NodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: targetAMI}}
	Env.ExpectUpdated(NodeClass)
	if inPlace {
		Env.EventuallyExpectDrifted(before.nodeClaims...)
	}
	replicas := len(before.nodeClaims)
	// In place, the pool never launches another instance, even below its node limit
	maxNodeClaims := lo.Ternary(inPlace, replicas, replicas+budget)
	names := lo.Map(before.nodeClaims, func(nc *karpv1.NodeClaim, _ int) string { return nc.Name })
	seen := sets.New(before.instanceIDs()...)
	rebootSucceededAt := map[string]time.Time{}
	Eventually(func(g Gomega) {
		r := listRollout(g)
		peakRebooting = max(peakRebooting, r.rebooting)
		if len(r.nodeClaims) > maxNodeClaims {
			StopTrying(fmt.Sprintf("expected at most %d NodeClaims, got %d: %v", maxNodeClaims, len(r.nodeClaims), r.state)).Now()
		}
		if r.disrupting > budget {
			StopTrying(fmt.Sprintf("expected at most %d disrupting nodes, got %d: %v", budget, r.disrupting, r.state)).Now()
		}
		if unavailable := max(len(r.nodeClaims), replicas) - r.available; unavailable > budget {
			StopTrying(fmt.Sprintf("expected at most %d unavailable nodes, got %d: %v", budget, unavailable, r.state)).Now()
		}
		if inPlace {
			if len(r.deleting) > 0 {
				StopTrying(fmt.Sprintf("NodeClaims %v are being deleted, so their AMI drift wasn't resolved in place: %v", r.deleting, r.state)).Now()
			}
			if len(r.rebootFailed) > 0 {
				StopTrying(fmt.Sprintf("NodeClaim reboots failed: %v", r.rebootFailed)).Now()
			}
			for _, nc := range r.nodeClaims {
				expectSwapped(g, nc, before.instances[nc.Name], rebootSucceededAt)
			}
			g.Expect(lo.Map(r.nodeClaims, func(nc karpv1.NodeClaim, _ int) string { return nc.Name })).To(ConsistOf(names), "%v", r.state)
		} else {
			seen.Insert(lo.FilterMap(r.nodeClaims, func(nc karpv1.NodeClaim, _ int) (string, bool) {
				return Env.ExpectParsedProviderID(nc.Status.ProviderID), nc.Status.ProviderID != ""
			})...)
			if tasks := Env.GetReplaceRootVolumeTasks(sets.List(seen)...); len(tasks) > 0 {
				StopTrying(fmt.Sprintf("expected no replace root volume tasks, got %v", lo.Map(tasks, func(t ec2types.ReplaceRootVolumeTask, _ int) string {
					return fmt.Sprintf("%s(instance=%s state=%s)", awssdk.ToString(t.ReplaceRootVolumeTaskId), awssdk.ToString(t.InstanceId), t.TaskState)
				}))).Now()
			}
			g.Expect(r.nodeClaims).To(HaveEach(HaveField("Name", Not(BeElementOf(names)))), "not every NodeClaim was replaced: %v", r.state)
		}
		g.Expect(r.nodeClaims).To(HaveLen(replicas), "%v", r.state)
		g.Expect(r.available).To(Equal(replicas), "%v", r.state)
		g.Expect(r.nodeClaims).To(HaveEach(HaveField("Status.ImageID", targetAMI)), "%v", r.state)
	}).WithTimeout(timeout).WithPolling(2 * time.Second).Should(Succeed())
	return peakRebooting
}

type rollout struct {
	nodeClaims                       []karpv1.NodeClaim
	rebooting, disrupting, available int
	// deleting and rebootFailed name the NodeClaims being deleted and those whose reboot failed, with its message
	deleting, rebootFailed, state []string
}

// listRollout lists the NodePool's NodeClaims and counts them. NodeClaims whose instance is terminating aren't
// counted, as in ConsistentlyExpectDisruptionsUntilNoneLeft.
func listRollout(g Gomega) rollout {
	nodeClaimList, nodeList := &karpv1.NodeClaimList{}, &corev1.NodeList{}
	g.Expect(Env.Client.List(Env, nodeClaimList, client.MatchingLabels{karpv1.NodePoolLabelKey: NodePool.Name})).To(Succeed())
	g.Expect(Env.Client.List(Env, nodeList, client.MatchingLabels{karpv1.NodePoolLabelKey: NodePool.Name})).To(Succeed())
	tainted := sets.New(lo.FilterMap(nodeList.Items, func(n corev1.Node, _ int) (string, bool) {
		return n.Spec.ProviderID, lo.ContainsBy(n.Spec.Taints, func(t corev1.Taint) bool { return t.MatchTaint(&karpv1.DisruptedNoScheduleTaint) })
	})...)
	r := rollout{nodeClaims: lo.Reject(nodeClaimList.Items, func(nc karpv1.NodeClaim, _ int) bool {
		return nc.StatusConditions().IsTrue(karpv1.ConditionTypeInstanceTerminating)
	})}
	for _, nc := range r.nodeClaims {
		rebooting, deleting := nc.StatusConditions().IsTrue(karpv1.ConditionTypeRebooting), !nc.DeletionTimestamp.IsZero()
		initialized := nc.StatusConditions().IsTrue(karpv1.ConditionTypeInitialized)
		r.rebooting += lo.Ternary(rebooting, 1, 0)
		r.disrupting += lo.Ternary(rebooting || deleting || tainted.Has(nc.Status.ProviderID), 1, 0)
		r.available += lo.Ternary(initialized && !rebooting && !deleting, 1, 0)
		if deleting {
			r.deleting = append(r.deleting, nc.Name)
		}
		if cond := nc.StatusConditions().Get(karpv1.ConditionTypeRebooting); cond != nil && cond.IsFalse() && cond.Reason == karpv1.RebootReasonFailed {
			r.rebootFailed = append(r.rebootFailed, fmt.Sprintf("%s: %s", nc.Name, cond.Message))
		}
		r.state = append(r.state, fmt.Sprintf("%s(%s initialized=%t rebooting=%t tainted=%t deleting=%t)",
			nc.Name, nc.Status.ProviderID, initialized, rebooting, tainted.Has(nc.Status.ProviderID), deleting))
	}
	return r
}

// expectSwapped checks that the NodeClaim kept its instance and rebooted onto targetAMI. It stops the poll when the
// NodeClaim rebooted imageIDPatchTimeout ago without status.imageID moving.
func expectSwapped(g Gomega, nc karpv1.NodeClaim, instance ec2types.Instance, rebootSucceededAt map[string]time.Time) {
	cond := nc.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	g.Expect(nc.Status.ProviderID).To(HaveSuffix("/"+awssdk.ToString(instance.InstanceId)), "NodeClaim %s has a new instance", nc.Name)
	g.Expect(cond).ToNot(BeNil(), "NodeClaim %s hasn't rebooted", nc.Name)
	g.Expect(cond.IsFalse() && cond.Reason == karpv1.RebootReasonSucceeded).To(BeTrue(), "NodeClaim %s is %s (%s)", nc.Name, cond.Status, cond.Reason)
	// Karpenter patches status.imageID seconds after the task succeeds, so a reboot that succeeded long ago without it
	// won't get it
	if at, ok := rebootSucceededAt[nc.Name]; !ok {
		rebootSucceededAt[nc.Name] = time.Now()
	} else if nc.Status.ImageID != targetAMI && time.Since(at) > imageIDPatchTimeout {
		StopTrying(fmt.Sprintf("NodeClaim %s rebooted over %s ago but status.imageID is %s, not %s", nc.Name, imageIDPatchTimeout, nc.Status.ImageID, targetAMI)).Now()
	}
	g.Expect(nc.Status.ImageID).To(Equal(targetAMI), "NodeClaim %s", nc.Name)
	g.Expect(nc.StatusConditions().IsTrue(karpv1.ConditionTypeDrifted)).To(BeFalse(), "NodeClaim %s is still drifted", nc.Name)
}

// expectSwappedInstances checks that each instance is the same one, still running and launched at the same time, and
// now runs targetAMI on a new root volume that keeps the root block device mapping's size, type, encryption and
// DeleteOnTermination, with its data volume still attached.
func expectSwappedInstances(before pool) {
	GinkgoHelper()
	for _, instance := range before.instances {
		id := awssdk.ToString(instance.InstanceId)
		after := Env.GetInstanceByID(id)
		Expect(after.State.Name).To(Equal(ec2types.InstanceStateNameRunning))
		Expect(awssdk.ToTime(after.LaunchTime)).To(Equal(awssdk.ToTime(instance.LaunchTime)))
		Expect(awssdk.ToString(after.ImageId)).To(Equal(targetAMI))
		newRootBDM, ok := aws.RootBlockDeviceMapping(after)
		Expect(ok).To(BeTrue())
		newRoot := awssdk.ToString(newRootBDM.Ebs.VolumeId)
		Expect(newRoot).ToNot(Equal(aws.RootVolumeID(instance)))
		Expect(newRootBDM.Ebs.DeleteOnTermination).To(HaveValue(BeTrue()))
		volume := Env.GetVolume(newRoot)
		Expect(volume).To(HaveField("Size", HaveValue(Equal(int32(30)))))
		Expect(volume).To(HaveField("VolumeType", Equal(ec2types.VolumeTypeGp3)))
		Expect(volume).To(HaveField("Encrypted", HaveValue(BeTrue())))
		dataVolumeID := dataVolumeID(instance)
		Expect(lo.ContainsBy(after.BlockDeviceMappings, func(bdm ec2types.InstanceBlockDeviceMapping) bool {
			return bdm.Ebs != nil && awssdk.ToString(bdm.Ebs.VolumeId) == dataVolumeID
		})).To(BeTrue(), "data volume %s is no longer attached to instance %s", dataVolumeID, id)
	}
}

// expectOneTaskPerInstance checks that Karpenter, whose tasks carry its token tag, created exactly one task on each
// instance, and that it replaced the root volume from targetAMI.
func expectOneTaskPerInstance(instanceIDs []string) {
	GinkgoHelper()
	ours := lo.Filter(Env.GetReplaceRootVolumeTasks(instanceIDs...), func(t ec2types.ReplaceRootVolumeTask, _ int) bool {
		return lo.ContainsBy(t.Tags, func(tag ec2types.Tag) bool { return awssdk.ToString(tag.Key) == rootvolume.TokenTagKey })
	})
	byInstance := lo.GroupBy(ours, func(t ec2types.ReplaceRootVolumeTask) string { return awssdk.ToString(t.InstanceId) })
	for _, id := range instanceIDs {
		tasks := byInstance[id]
		Expect(tasks).To(HaveLen(1), "expected one Karpenter task on instance %s, got %v", id, lo.Map(tasks, func(t ec2types.ReplaceRootVolumeTask, _ int) string {
			return fmt.Sprintf("%s(image=%s state=%s)", awssdk.ToString(t.ReplaceRootVolumeTaskId), awssdk.ToString(t.ImageId), t.TaskState)
		}))
		Expect(tasks[0].TaskState).To(Equal(ec2types.ReplaceRootVolumeTaskStateSucceeded), "task %s on instance %s", awssdk.ToString(tasks[0].ReplaceRootVolumeTaskId), id)
		Expect(awssdk.ToString(tasks[0].ImageId)).To(Equal(targetAMI), "task %s on instance %s", awssdk.ToString(tasks[0].ReplaceRootVolumeTaskId), id)
	}
}

// eventuallyExpectRootsReleased checks that each instance's original root volume is deleted, or, unless swapped, is
// still attached to its own running instance. With swapped, every original root must be deleted.
func eventuallyExpectRootsReleased(before pool, swapped bool) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		for _, instance := range before.instances {
			instanceID, volumeID := awssdk.ToString(instance.InstanceId), aws.RootVolumeID(instance)
			volume, ok := Env.GetVolumeIfExists(volumeID)
			if !ok {
				continue
			}
			g.Expect(swapped).To(BeFalse(), "replaced root volume %s of instance %s still exists (%s)", volumeID, instanceID, volume.State)
			attached := lo.ContainsBy(volume.Attachments, func(a ec2types.VolumeAttachment) bool {
				return awssdk.ToString(a.InstanceId) == instanceID && a.State == ec2types.VolumeAttachmentStateAttached
			})
			g.Expect(attached).To(BeTrue(), "root volume %s is no longer attached to instance %s but still exists (%s)", volumeID, instanceID, volume.State)
			g.Expect(Env.GetInstanceByID(instanceID).State.Name).To(Equal(ec2types.InstanceStateNameRunning),
				"root volume %s outlives instance %s", volumeID, instanceID)
		}
	}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
}

// expectNoInPlaceUpgradeStatus checks that the EC2NodeClass reports nothing about in-place upgrades. The controller
// patches status.amis and their inPlaceUpgrade together, so once the AMIs are listed a short Consistently suffices.
func expectNoInPlaceUpgradeStatus() {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(Env.Client.Get(Env, client.ObjectKeyFromObject(NodeClass), NodeClass)).To(Succeed())
		g.Expect(NodeClass.Status.AMIs).ToNot(BeEmpty())
	}).Should(Succeed())
	Consistently(func(g Gomega) {
		g.Expect(Env.Client.Get(Env, client.ObjectKeyFromObject(NodeClass), NodeClass)).To(Succeed())
		for _, ami := range NodeClass.Status.AMIs {
			g.Expect(ami.InPlaceUpgrade).To(BeNil(), "AMI %s has inPlaceUpgrade status", ami.ID)
		}
		g.Expect(NodeClass.StatusConditions().Get(v1.ConditionTypeInPlaceUpgradeAuthorized)).To(BeNil())
	}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
}

// ineligibleSecurityGroup creates a security group and selects it with the discovered ones. Removing it in the same
// edit as the AMI change makes the drift more than AMI drift.
func ineligibleSecurityGroup() (removeFromNodeClass func()) {
	GinkgoHelper()
	sgID := Env.ExpectTestSecurityGroupCreated(fmt.Sprintf("rootvolume-%s", NodeClass.Name))
	discovered := lo.Map(Env.DiscoveredSecurityGroups(), func(sg aws.SecurityGroup, _ int) v1.SecurityGroupSelectorTerm {
		return v1.SecurityGroupSelectorTerm{ID: awssdk.ToString(sg.GroupId)}
	})
	Expect(discovered).ToNot(BeEmpty())
	NodeClass.Spec.SecurityGroupSelectorTerms = append([]v1.SecurityGroupSelectorTerm{{ID: sgID}}, discovered...)
	return func() { NodeClass.Spec.SecurityGroupSelectorTerms = discovered }
}

func dataVolumeID(instance ec2types.Instance) string {
	GinkgoHelper()
	bdm, ok := lo.Find(instance.BlockDeviceMappings, func(bdm ec2types.InstanceBlockDeviceMapping) bool {
		return awssdk.ToString(bdm.DeviceName) == dataDeviceName && bdm.Ebs != nil
	})
	Expect(ok).To(BeTrue(), "instance %s has no %s volume", awssdk.ToString(instance.InstanceId), dataDeviceName)
	return awssdk.ToString(bdm.Ebs.VolumeId)
}

// The data volume is written raw, without a filesystem, so the check needs no formatting or mounts. Its device is found
// by its EBS serial (the volume ID without the dash), or by the block device mapping name.
const findDataDevice = `set -eu
DEV=""
for d in "/host-dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_$(echo "$VOLUME_ID" | tr -d -)" /host-dev/xvdb; do
  if [ -e "$d" ]; then DEV="$d"; break; fi
done
if [ -z "$DEV" ]; then
  echo "data volume $VOLUME_ID not found"; ls -l /host-dev/disk/by-id || true; exit 1
fi
`

const writeMarkersScript = findDataDevice + `printf '%s' "$MARKER" > /instance-store/rootvolume-marker
printf '%-512s' "$MARKER" | dd of="$DEV" bs=512 count=1
sync
echo "wrote $MARKER to instance store and $DEV"
`

const readMarkersScript = findDataDevice + `store="$(cat /instance-store/rootvolume-marker)"
data="$(dd if="$DEV" bs=512 count=1 2>/dev/null | tr -d ' ')"
echo "instance store: $store, data volume ($DEV): $data, expected: $MARKER"
[ "$store" = "$MARKER" ] && [ "$data" = "$MARKER" ]
`

// runMarkerPods runs the script on every node in the pool, in a privileged pod with the host's devices and instance
// store mounted, and waits for each pod to exit 0. A pod that fails stops the wait with its logs.
func runMarkerPods(p pool, name, marker, script string) {
	GinkgoHelper()
	pods := lo.Map(p.nodeClaims, func(nc *karpv1.NodeClaim, i int) *corev1.Pod {
		pod := coretest.Pod(coretest.PodOptions{
			ObjectMeta:    metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", name, i)},
			Image:         aws.EphemeralInitContainerImage,
			NodeSelector:  map[string]string{corev1.LabelHostname: nc.Status.NodeName},
			RestartPolicy: corev1.RestartPolicyNever,
			Command:       []string{"sh", "-c", script},
		})
		container := &pod.Spec.Containers[0]
		container.Env = []corev1.EnvVar{{Name: "MARKER", Value: marker}, {Name: "VOLUME_ID", Value: dataVolumeID(p.instances[nc.Name])}}
		container.SecurityContext = &corev1.SecurityContext{Privileged: lo.ToPtr(true)}
		container.VolumeMounts = []corev1.VolumeMount{{Name: "dev", MountPath: "/host-dev"}, {Name: "instance-store", MountPath: "/instance-store"}}
		pod.Spec.Volumes = []corev1.Volume{
			{Name: "dev", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/dev"}}},
			// Directory, not DirectoryOrCreate: a missing mount must fail, not write to the root volume
			{Name: "instance-store", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
				Path: instanceStoreMount, Type: lo.ToPtr(corev1.HostPathDirectory),
			}}},
		}
		Env.ExpectCreated(pod)
		return pod
	})
	logs := func(pod *corev1.Pod) string {
		out, err := Env.KubeClient.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(Env)
		return lo.Ternary(err != nil, fmt.Sprintf("(no logs: %s)", err), strings.TrimSpace(string(out)))
	}
	for _, pod := range pods {
		Eventually(func(g Gomega) {
			g.Expect(Env.Client.Get(Env, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
			if pod.Status.Phase == corev1.PodFailed {
				StopTrying(fmt.Sprintf("pod %s failed: %s", pod.Name, logs(pod))).Now()
			}
			g.Expect(pod.Status.Phase).To(Equal(corev1.PodSucceeded))
		}).WithTimeout(5 * time.Minute).Should(Succeed())
		GinkgoWriter.Printf("pod %s: %s\n", pod.Name, logs(pod))
	}
}
