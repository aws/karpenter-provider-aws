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

package rootvolume_test

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/status"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	clock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudproviderfake "sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awscloudprovider "github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/nodeclaim/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	rootvolumeprovider "github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var stop context.CancelFunc
var env *coretest.Environment
var fakeEC2API *fake.EC2API
var fakeClock *clock.FakeClock
var provider *rootvolumeprovider.DefaultProvider
var controller *rootvolume.Controller
var fakeRecorder *record.FakeRecorder

func TestAPIs(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "RootVolumeController")
}

var _ = BeforeSuite(func() {
	ctx, stop = context.WithCancel(ctx)
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{InPlaceDrift: lo.ToPtr(true)}}))
	ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReplaceRootVolume: lo.ToPtr(true)}}))
	env = coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithCRDs(v1alpha1.CRDs...))
	fakeEC2API = fake.NewEC2API()
})

var _ = AfterSuite(func() {
	stop()
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = BeforeEach(func() {
	fakeEC2API.Reset()
	fakeClock = clock.NewFakeClock(time.Now().Truncate(time.Second))
	// A fresh provider per spec so the task cache doesn't leak between specs
	provider = rootvolumeprovider.NewDefaultProvider(ctx, fakeEC2API, fakeClock, "test-cluster", cache.New(awscache.RootVolumeTasksTTL, awscache.DefaultCleanupInterval),
		cache.New(awscache.RootVolumeSnapshotsTTL, awscache.DefaultCleanupInterval))
	fakeRecorder = record.NewFakeRecorder(10)
	controller = rootvolume.NewController(env.Client, corecloudproviderfake.NewCloudProvider(), fakeClock, events.NewRecorder(fakeRecorder), provider)
})

var _ = AfterEach(func() {
	ExpectCleanedUp(ctx, env.Client)
})

// withConditions replaces the NodeClaim's conditions with Launched=True and, unless rebooting is nil, a Rebooting
// condition that transitioned at the given time.
func withConditions(nc *karpv1.NodeClaim, rebooting *metav1.ConditionStatus, reason string, transitioned time.Time) *karpv1.NodeClaim {
	nc.Status.Conditions = []status.Condition{{
		Type: karpv1.ConditionTypeLaunched, Status: metav1.ConditionTrue, Reason: karpv1.ConditionTypeLaunched,
		LastTransitionTime: metav1.NewTime(transitioned.Add(-time.Hour)), ObservedGeneration: nc.Generation,
	}}
	if rebooting != nil {
		nc.Status.Conditions = append(nc.Status.Conditions, status.Condition{
			Type: karpv1.ConditionTypeRebooting, Status: *rebooting, Reason: reason, Message: "",
			LastTransitionTime: metav1.NewTime(transitioned), ObservedGeneration: nc.Generation,
		})
	}
	return nc
}

var (
	conditionTrue  = lo.ToPtr(metav1.ConditionTrue)
	conditionFalse = lo.ToPtr(metav1.ConditionFalse)
)

var _ = Describe("InScope", func() {
	var nodeClaim *karpv1.NodeClaim
	BeforeEach(func() {
		nodeClaim = coretest.NodeClaim(karpv1.NodeClaim{Status: karpv1.NodeClaimStatus{ProviderID: fake.RandomProviderID()}})
	})
	now := time.Now()

	It("should include a rebooting NodeClaim, however long ago its reboot started", func() {
		Expect(rootvolume.InScope(withConditions(nodeClaim, conditionTrue, karpv1.RebootReasonIssued, now.Add(-48*time.Hour)), now)).To(BeTrue())
	})
	DescribeTable("should include a NodeClaim whose reboot ended within the window",
		func(reason string) {
			Expect(rootvolume.InScope(withConditions(nodeClaim, conditionFalse, reason, now.Add(-rootvolume.ImageIDWindow+time.Minute)), now)).To(BeTrue())
		},
		Entry("succeeded", karpv1.RebootReasonSucceeded),
		Entry("failed", karpv1.RebootReasonFailed),
		Entry("other", "SomethingElse"),
	)
	It("should include a drifted NodeClaim, however long ago its reboot ended", func() {
		withConditions(nodeClaim, conditionFalse, karpv1.RebootReasonSucceeded, now.Add(-48*time.Hour))
		nodeClaim.StatusConditions().SetTrue(karpv1.ConditionTypeDrifted)
		Expect(rootvolume.InScope(nodeClaim, now)).To(BeTrue())
	})
	It("should exclude a NodeClaim that isn't drifted and whose reboot ended before the window", func() {
		Expect(rootvolume.InScope(withConditions(nodeClaim, conditionFalse, karpv1.RebootReasonSucceeded, now.Add(-rootvolume.ImageIDWindow)), now)).To(BeFalse())
	})
	DescribeTable("should exclude a NodeClaim out of scope",
		func(rebooting *metav1.ConditionStatus, mutate func(*karpv1.NodeClaim)) {
			withConditions(nodeClaim, rebooting, karpv1.RebootReasonIssued, now)
			mutate(nodeClaim)
			Expect(rootvolume.InScope(nodeClaim, now)).To(BeFalse())
		},
		Entry("that never rebooted", nil, func(*karpv1.NodeClaim) {}),
		Entry("that is not launched", conditionTrue, func(nc *karpv1.NodeClaim) { nc.Status.Conditions[0].Status = metav1.ConditionFalse }),
		Entry("without a provider ID", conditionTrue, func(nc *karpv1.NodeClaim) { nc.Status.ProviderID = "" }),
		Entry("that is deleting", conditionTrue, func(nc *karpv1.NodeClaim) { nc.DeletionTimestamp = lo.ToPtr(metav1.NewTime(now)) }),
	)
})

var _ = Describe("Controller", func() {
	var instanceID, launchImageID, targetImageID, token string
	var nodeClaim *karpv1.NodeClaim

	putTask := func(imageID, token string, state ec2types.ReplaceRootVolumeTaskState) string {
		id := fake.ReplaceRootVolumeTaskID()
		task := ec2types.ReplaceRootVolumeTask{
			ReplaceRootVolumeTaskId: aws.String(id),
			InstanceId:              aws.String(instanceID),
			ImageId:                 lo.EmptyableToPtr(imageID),
			TaskState:               state,
			StartTime:               aws.String(fakeClock.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339)),
		}
		if token != "" {
			task.Tags = []ec2types.Tag{{Key: aws.String(rootvolumeprovider.TokenTagKey), Value: aws.String(token)}}
		}
		fakeEC2API.PutReplaceRootVolumeTask(task)
		return id
	}
	// apply stores the NodeClaim with the given Rebooting state, since ExpectApplied's status write sets conditions
	drifted := func(nc *karpv1.NodeClaim) { nc.StatusConditions().SetTrue(karpv1.ConditionTypeDrifted) }
	apply := func(rebooting *metav1.ConditionStatus, reason string, transitioned time.Time, mutate ...func(*karpv1.NodeClaim)) {
		GinkgoHelper()
		ExpectApplied(ctx, env.Client, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		stored := nodeClaim.DeepCopy()
		withConditions(nodeClaim, rebooting, reason, transitioned)
		for _, m := range mutate {
			m(nodeClaim)
		}
		nodeClaim.Status.ImageID = launchImageID
		Expect(env.Client.Status().Patch(ctx, nodeClaim, client.MergeFrom(stored))).To(Succeed())
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
	}

	BeforeEach(func() {
		instanceID = fake.InstanceID()
		launchImageID = fake.ImageID()
		targetImageID = fake.ImageID()
		token = rootvolumeprovider.Token("operation-" + instanceID)
		nodeClaim = coretest.NodeClaim(karpv1.NodeClaim{Status: karpv1.NodeClaimStatus{ProviderID: fake.ProviderID(instanceID)}})
	})
	AfterEach(func() {
		// The controller never reads the instance provider, whose cache would serve the launch image
		Expect(fakeEC2API.DescribeInstancesBehavior.Calls()).To(Equal(0))
	})

	DescribeTable("should not read the task while root volume replacement is disabled",
		func(gateOff func() context.Context) {
			apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
			putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateSucceeded)
			result := ExpectObjectReconciled(gateOff(), env.Client, controller, nodeClaim)
			Expect(result.RequeueAfter).To(BeZero())
			Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(BeZero())
			Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))
		},
		Entry("by the ReplaceRootVolume AWS feature gate", func() context.Context {
			return options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReplaceRootVolume: lo.ToPtr(false)}}))
		}),
		Entry("by the InPlaceDrift feature gate", func() context.Context {
			return coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{InPlaceDrift: lo.ToPtr(false)}}))
		}),
	)
	It("should do nothing when the instance has no task", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))
	})
	It("should requeue while the task runs and patch the image once it succeeds", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		id := putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateInProgress)
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(Equal(rootvolume.PollInterval))
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))

		fakeEC2API.SetReplaceRootVolumeTaskState(id, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		fakeClock.Step(rootvolume.PollInterval)
		result = ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(targetImageID))
	})
	It("should keep requeueing an unfinished task after the reboot ended until it is stuck, and patch the image if it succeeds later", func() {
		apply(conditionFalse, karpv1.RebootReasonSucceeded, fakeClock.Now(), drifted)
		id := putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateInProgress)
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(Equal(rootvolume.PollInterval))
		// A task that runs long after the reboot ended stays in scope, so its result isn't lost
		fakeClock.Step(awscloudprovider.RootVolumeTaskStuckTimeout - time.Second)
		result = ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(Equal(rootvolume.PollInterval))
		Expect(fakeRecorder.Events).ToNot(Receive())
		// Past the timeout the task is stuck, so polling slows down with a warning
		fakeClock.Step(time.Second)
		result = ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(Equal(rootvolume.StuckPollInterval))
		Expect(fakeRecorder.Events).To(Receive(And(ContainSubstring("Warning RootVolumeReplacementStuck"), ContainSubstring(id))))
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))

		// The slow poll still records a swap that finishes late, after drift cleared and outside the window
		fakeEC2API.SetReplaceRootVolumeTaskState(id, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		fakeClock.Step(rootvolume.ImageIDWindow)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		stored := nodeClaim.DeepCopy()
		Expect(nodeClaim.StatusConditions().Clear(karpv1.ConditionTypeDrifted)).To(Succeed())
		Expect(env.Client.Status().Patch(ctx, nodeClaim, client.MergeFrom(stored))).To(Succeed())
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(rootvolume.InScope(nodeClaim, fakeClock.Now())).To(BeFalse())
		result = ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(targetImageID))
		// The finished task is then served from the cache without another describe
		fakeClock.Step(30 * time.Minute)
		calls := fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()
		result = ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(calls))
	})
	DescribeTable("should slow requeueing every unfinished task state once it is stuck after the reboot ended",
		func(state ec2types.ReplaceRootVolumeTaskState) {
			apply(conditionFalse, karpv1.RebootReasonSucceeded, fakeClock.Now().Add(-awscloudprovider.RootVolumeTaskStuckTimeout+time.Minute), drifted)
			putTask(targetImageID, token, state)
			result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
			Expect(result.RequeueAfter).To(Equal(rootvolume.PollInterval))
			fakeClock.Step(time.Minute)
			result = ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
			Expect(result.RequeueAfter).To(Equal(rootvolume.StuckPollInterval))
			Expect(fakeRecorder.Events).To(Receive(ContainSubstring("Warning RootVolumeReplacementStuck")))
		},
		Entry("pending", ec2types.ReplaceRootVolumeTaskStatePending),
		Entry("in-progress", ec2types.ReplaceRootVolumeTaskStateInProgress),
		Entry("failing", ec2types.ReplaceRootVolumeTaskStateFailing),
		Entry("failing-detached", rootvolumeprovider.TaskStateFailingDetached),
		Entry("an unknown state", ec2types.ReplaceRootVolumeTaskState("paused")),
	)
	It("should keep requeueing an unfinished task while rebooting, however long ago the reboot started", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now().Add(-2*awscloudprovider.RootVolumeTaskStuckTimeout))
		putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateInProgress)
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(Equal(rootvolume.PollInterval))
	})
	It("should read once after a restart for a reboot that ended long ago, then answer from the cache", func() {
		apply(conditionFalse, karpv1.RebootReasonSucceeded, fakeClock.Now().Add(-2*time.Hour), drifted)
		// The new process hasn't read this instance, so one describe checks for a task still running from before
		calls := fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(calls + 1))
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(calls + 1))
	})
	It("should patch the image however long ago the reboot finished while the NodeClaim is drifted", func() {
		apply(conditionFalse, karpv1.RebootReasonSucceeded, fakeClock.Now().Add(-2*time.Hour), drifted)
		putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(targetImageID))
	})
	It("should patch the image within the window after the reboot ended though drift was already cleared", func() {
		apply(conditionFalse, karpv1.RebootReasonSucceeded, fakeClock.Now().Add(-rootvolume.ImageIDWindow+time.Minute))
		putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(targetImageID))
	})
	It("should leave out a NodeClaim that isn't drifted and whose reboot ended before the window", func() {
		apply(conditionFalse, karpv1.RebootReasonSucceeded, fakeClock.Now().Add(-rootvolume.ImageIDWindow))
		Expect(rootvolume.InScope(nodeClaim, fakeClock.Now())).To(BeFalse())
		Expect(rootvolume.InScope(nodeClaim, fakeClock.Now().Add(-time.Second))).To(BeTrue())
	})
	It("should patch only status.imageID", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		stale := nodeClaim.DeepCopy()
		// The reboot lifecycle moves on after the controller read the NodeClaim
		latest := ExpectExists(ctx, env.Client, nodeClaim)
		stored := latest.DeepCopy()
		latest.StatusConditions().SetFalse(karpv1.ConditionTypeRebooting, karpv1.RebootReasonSucceeded, "rebooted")
		latest.Status.NodeName = "renamed"
		Expect(env.Client.Status().Patch(ctx, latest, client.MergeFrom(stored))).To(Succeed())

		_, err := controller.Reconcile(ctx, stale)
		Expect(err).ToNot(HaveOccurred())
		result := ExpectExists(ctx, env.Client, nodeClaim)
		Expect(result.Status.ImageID).To(Equal(targetImageID))
		Expect(result.Status.NodeName).To(Equal("renamed"))
		Expect(result.StatusConditions().Get(karpv1.ConditionTypeRebooting).Reason).To(Equal(karpv1.RebootReasonSucceeded))
	})
	It("should not patch when the image already matches", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		putTask(launchImageID, token, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		resourceVersion := nodeClaim.ResourceVersion
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(ExpectExists(ctx, env.Client, nodeClaim).ResourceVersion).To(Equal(resourceVersion))
	})
	It("should never write an empty image", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		// a launch-state or snapshot task has no image
		putTask("", token, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		resourceVersion := nodeClaim.ResourceVersion
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		latest := ExpectExists(ctx, env.Client, nodeClaim)
		Expect(latest.Status.ImageID).To(Equal(launchImageID))
		Expect(latest.ResourceVersion).To(Equal(resourceVersion))
	})
	DescribeTable("should not patch for a failed task",
		func(state ec2types.ReplaceRootVolumeTaskState) {
			apply(conditionFalse, karpv1.RebootReasonFailed, fakeClock.Now())
			putTask(targetImageID, token, state)
			result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
			Expect(result.RequeueAfter).To(BeZero())
			Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))
		},
		Entry("failed", ec2types.ReplaceRootVolumeTaskStateFailed),
		Entry("failed-detached", ec2types.ReplaceRootVolumeTaskStateFailedDetached),
	)
	It("should ignore tasks Karpenter did not create", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		putTask(targetImageID, "", ec2types.ReplaceRootVolumeTaskStateSucceeded)
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))
	})
	It("should not look up tasks for a NodeClaim out of scope", func() {
		apply(conditionFalse, karpv1.RebootReasonSucceeded, fakeClock.Now().Add(-time.Hour))
		// This process already read the instance and found no task
		_, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		calls := fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()
		putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(calls))
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))
	})
	It("should return describe errors so the NodeClaim is retried", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded"})
		Expect(ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClaim).Error()).To(ContainSubstring("RequestLimitExceeded"))
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))
	})
	It("should leave the NodeClaim alone while the role can't describe tasks", func() {
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		fakeEC2API.DenyDescribeReplaceRootVolumeTasks(true)
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Status.ImageID).To(Equal(launchImageID))
	})
	Context("detached", func() {
		It("should count the failing-detached failure it acts on", func() {
			count := func() float64 {
				total := 0.0
				for _, o := range []string{"succeeded", "failed", "failed_detached"} {
					if m, ok := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": o}); ok {
						total += m.GetCounter().GetValue()
					}
				}
				return total
			}
			detached := func() float64 {
				m, ok := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "failed_detached"})
				return lo.Ternary(ok, m.GetCounter().GetValue(), 0)
			}
			before, beforeDetached := count(), detached()
			nodeClaim.Finalizers = []string{karpv1.TerminationFinalizer}
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{karpv1.RebootTerminationGracePeriodAnnotationKey: "1m"})
			apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now().Add(-10*time.Minute))
			id := putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateInProgress)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
			fakeEC2API.SetReplaceRootVolumeTaskState(id, rootvolumeprovider.TaskStateFailingDetached)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
			deleted := ExpectExists(ctx, env.Client, nodeClaim)
			Expect(deleted.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(count()).To(Equal(before + 1))
			Expect(detached()).To(Equal(beforeDetached + 1))
			// Reading the task again while the NodeClaim terminates doesn't count it twice.
			ExpectObjectReconciled(ctx, env.Client, controller, deleted)
			Expect(count()).To(Equal(before + 1))
			ExpectFinalizersRemoved(ctx, env.Client, deleted)
		})
		DescribeTable("should fail the reboot right away when this reboot's task left the instance without a root volume",
			func(state ec2types.ReplaceRootVolumeTaskState) {
				nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{karpv1.RebootTerminationGracePeriodAnnotationKey: "1m"})
				nodeClaim.Finalizers = []string{karpv1.TerminationFinalizer}
				apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now().Add(-10*time.Minute))
				id := putTask(targetImageID, token, state)
				result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
				Expect(result.RequeueAfter).To(BeZero())
				deleted := ExpectExists(ctx, env.Client, nodeClaim)
				Expect(deleted.DeletionTimestamp.IsZero()).To(BeFalse())
				Expect(deleted.Annotations).To(HaveKeyWithValue(karpv1.NodeClaimTerminationTimestampAnnotationKey, fakeClock.Now().Add(time.Minute).Format(time.RFC3339)))
				Expect(fakeRecorder.Events).To(Receive(And(ContainSubstring("RootVolumeReplacementDetached"), ContainSubstring(id))))
				ExpectFinalizersRemoved(ctx, env.Client, deleted)
			},
			// EC2 holds the task failing-detached for about 30 minutes with the instance unreachable, then fails it.
			Entry("failing-detached, before EC2 fails it", rootvolumeprovider.TaskStateFailingDetached),
			Entry("failed-detached", ec2types.ReplaceRootVolumeTaskStateFailedDetached),
		)
		It("should keep polling a failing task that still has its root volume attached", func() {
			apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now().Add(-10*time.Minute))
			putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateFailing)
			result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
			Expect(result.RequeueAfter).To(Equal(rootvolume.PollInterval))
			Expect(ExpectExists(ctx, env.Client, nodeClaim).DeletionTimestamp.IsZero()).To(BeTrue())
		})
		It("should leave a failed task alone, since the instance boots its original root volume", func() {
			apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now().Add(-10*time.Minute))
			putTask(targetImageID, token, ec2types.ReplaceRootVolumeTaskStateFailed)
			ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
			Expect(ExpectExists(ctx, env.Client, nodeClaim).DeletionTimestamp.IsZero()).To(BeTrue())
		})
	})
	It("should ignore a malformed provider ID", func() {
		nodeClaim.Status.ProviderID = "malformed"
		apply(conditionTrue, karpv1.RebootReasonIssued, fakeClock.Now())
		result := ExpectObjectReconciled(ctx, env.Client, controller, nodeClaim)
		Expect(result.RequeueAfter).To(BeZero())
		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
	})
})
