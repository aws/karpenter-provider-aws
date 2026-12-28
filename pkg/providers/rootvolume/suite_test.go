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
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	clock "k8s.io/utils/clock/testing"

	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

const clusterName = "test-cluster"

var ctx context.Context
var stop context.CancelFunc
var fakeEC2API *fake.EC2API
var fakeClock *clock.FakeClock
var provider *rootvolume.DefaultProvider
var taskCache *cache.Cache
var snapshotCache *cache.Cache

func TestRootVolume(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "RootVolumeProvider")
}

var _ = BeforeSuite(func() {
	ctx, stop = context.WithCancel(ctx)
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{InPlaceDrift: lo.ToPtr(true)}}))
	ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReplaceRootVolume: lo.ToPtr(true)}}))
	fakeEC2API = fake.NewEC2API()
})

var _ = AfterSuite(func() {
	stop()
})

var _ = BeforeEach(func() {
	fakeEC2API.Reset()
	fakeClock = clock.NewFakeClock(time.Now())
	taskCache = cache.New(awscache.RootVolumeTasksTTL, awscache.DefaultCleanupInterval)
	snapshotCache = cache.New(awscache.RootVolumeSnapshotsTTL, awscache.DefaultCleanupInterval)
	provider = rootvolume.NewDefaultProvider(ctx, fakeEC2API, fakeClock, clusterName, taskCache, snapshotCache)
	rootvolume.TasksTotal.Reset()
	rootvolume.TaskDurationSeconds.Reset()
})

// putTask stores a task in the fake EC2 API. token "" means a task Karpenter did not create.
func putTask(instanceID, imageID, token string, state ec2types.ReplaceRootVolumeTaskState, start time.Time) string {
	id := fake.ReplaceRootVolumeTaskID()
	task := ec2types.ReplaceRootVolumeTask{
		ReplaceRootVolumeTaskId: aws.String(id),
		InstanceId:              aws.String(instanceID),
		ImageId:                 aws.String(imageID),
		TaskState:               state,
		StartTime:               aws.String(start.UTC().Format(time.RFC3339)),
	}
	if token != "" {
		task.Tags = []ec2types.Tag{{Key: aws.String(rootvolume.TokenTagKey), Value: aws.String(token)}}
	}
	if state == ec2types.ReplaceRootVolumeTaskStateSucceeded || state == ec2types.ReplaceRootVolumeTaskStateFailed ||
		state == ec2types.ReplaceRootVolumeTaskStateFailedDetached {
		task.CompleteTime = aws.String(start.Add(5 * time.Minute).UTC().Format(time.RFC3339))
	}
	fakeEC2API.PutReplaceRootVolumeTask(task)
	return id
}

// finish moves a stored task to state, completing it five minutes after it started.
func finish(id string, state ec2types.ReplaceRootVolumeTaskState) {
	task, ok := fakeEC2API.GetReplaceRootVolumeTask(id)
	Expect(ok).To(BeTrue())
	start, err := time.Parse(time.RFC3339, aws.ToString(task.StartTime))
	Expect(err).ToNot(HaveOccurred())
	task.TaskState = state
	task.CompleteTime = aws.String(start.Add(5 * time.Minute).UTC().Format(time.RFC3339))
	fakeEC2API.PutReplaceRootVolumeTask(task)
}

func describeCalls() int { return fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls() }
func createCalls() int   { return fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Calls() }

var _ = Describe("Root volume replacement disabled", func() {
	var instanceID, imageID, operationID string
	var gateOff context.Context
	BeforeEach(func() {
		instanceID = fake.InstanceID()
		imageID = fake.ImageID()
		operationID = "operation-" + instanceID
		// The operation's task was started, and cached, before the gate was disabled.
		putTask(instanceID, imageID, rootvolume.Token(operationID), ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
		Expect(provider.Get(ctx, instanceID)).ToNot(BeNil())
		describes, creates := describeCalls(), createCalls()
		DeferCleanup(func() {
			Expect(describeCalls()).To(Equal(describes))
			Expect(createCalls()).To(Equal(creates))
		})
	})

	for _, gate := range []struct {
		name string
		off  func(context.Context) context.Context
	}{
		{"the ReplaceRootVolume AWS feature gate", func(ctx context.Context) context.Context {
			return options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReplaceRootVolume: lo.ToPtr(false)}}))
		}},
		{"the InPlaceDrift feature gate", func(ctx context.Context) context.Context {
			return coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{InPlaceDrift: lo.ToPtr(false)}}))
		}},
	} {
		Context("with "+gate.name+" disabled", func() {
			BeforeEach(func() { gateOff = gate.off(ctx) })
			It("should answer Get with no task without describing, cached or not", func() {
				for _, opts := range [][]rootvolume.Options{nil, {rootvolume.SkipCache}} {
					task, err := provider.Get(gateOff, instanceID, opts...)
					Expect(err).ToNot(HaveOccurred())
					Expect(task).To(BeNil())
				}
				Expect(provider.Get(gateOff, fake.InstanceID())).To(BeNil())
			})
			It("should fail Replace without creating a task", func() {
				task, err := provider.Replace(gateOff, instanceID, imageID, operationID, nil)
				Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue(), "got %v", err)
				Expect(err).To(MatchError(rootvolume.ErrDisabled))
				Expect(task).To(BeNil())
			})
		})
	}
})

var _ = Describe("Token", func() {
	It("should be the 64 character hex SHA-256 of the operation ID", func() {
		operationID := "karpenter.sh/default/nodeclaim-abcde/reboot/0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0/2026-11-20T15:04:05Z"
		token := rootvolume.Token(operationID)
		Expect(token).To(HaveLen(64))
		Expect(token).To(MatchRegexp("^[0-9a-f]{64}$"))
		Expect(rootvolume.Token(operationID)).To(Equal(token))
		Expect(rootvolume.Token(operationID + "x")).ToNot(Equal(token))
		// SHA-256 of the empty string
		Expect(rootvolume.Token("")).To(Equal("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"))
	})
})

var _ = Describe("Replace rejections", func() {
	It("should return the operation's task on a retry even after the image's snapshot became unreadable", func() {
		instanceID := fake.InstanceID()
		created, err := provider.Replace(ctx, instanceID, "ami-1", "operation", nil)
		Expect(err).ToNot(HaveOccurred())
		// EC2 answers a token it has seen before it checks the snapshot, so the retry joins the task.
		fakeEC2API.SetReplaceRootVolumeTaskSnapshotUnreadable("ami-1")
		retried, err := provider.Replace(ctx, instanceID, "ami-1", "operation", nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(retried.ID).To(Equal(created.ID))
		// A new operation's create checks the snapshot.
		_, err = provider.Replace(ctx, fake.InstanceID(), "ami-1", "other", nil)
		Expect(awserrors.IsSnapshotNotFound(err)).To(BeTrue())
	})
	It("should fail the reboot when the root snapshot isn't readable, naming EC2's code", func() {
		fakeEC2API.SetReplaceRootVolumeTaskSnapshotUnreadable("ami-1")
		_, err := provider.Replace(ctx, fake.InstanceID(), "ami-1", "operation", nil)
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue())
		Expect(awserrors.IsSnapshotNotFound(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("replacing root volume, InvalidSnapshot.NotFound"))
	})
	It("should not report other deterministic rejections as an unreadable snapshot", func() {
		fakeEC2API.DenyReplaceRootVolumeTask("ec2:CreateReplaceRootVolumeTask")
		_, err := provider.Replace(ctx, fake.InstanceID(), "ami-1", "operation", nil)
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue())
		Expect(awserrors.IsSnapshotNotFound(err)).To(BeFalse())
	})
})

var _ = Describe("DeniedAction", func() {
	It("should name the action from EC2's message or fall back", func() {
		err := &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "You are not authorized to perform this operation. User: arn:aws:sts::123456789012:assumed-role/role/session " +
			"is not authorized to perform: ec2:CreateTags on resource: arn:aws:ec2:us-west-2:123456789012:replace-root-volume-task/* because no identity-based policy allows the ec2:CreateTags action."}
		Expect(awserrors.DeniedAction(fmt.Errorf("wrapped, %w", err), "fallback")).To(Equal("ec2:CreateTags"))
		Expect(awserrors.DeniedAction(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "nope"}, "fallback")).To(Equal("fallback"))
		Expect(awserrors.DeniedAction(fmt.Errorf("not an API error"), "fallback")).To(Equal("fallback"))
	})
})

var _ = Describe("IsReplaceRootVolumeRejected", func() {
	DescribeTable("should reject only the codes a retry can't fix",
		func(err error, rejected bool) {
			code, ok := awserrors.IsReplaceRootVolumeRejected(err)
			Expect(ok).To(Equal(rejected))
			if rejected {
				Expect(code).To(Equal(lo.Must(lo.ErrorsAs[smithy.APIError](err)).ErrorCode()))
			}
		},
		Entry("UnauthorizedOperation", &smithy.GenericAPIError{Code: "UnauthorizedOperation"}, true),
		Entry("InvalidSnapshot.NotFound", &smithy.GenericAPIError{Code: "InvalidSnapshot.NotFound"}, true),
		Entry("OperationNotPermitted", &smithy.GenericAPIError{Code: "OperationNotPermitted"}, true),
		Entry("an InvalidParameter code", &smithy.GenericAPIError{Code: "InvalidParameterCombination"}, true),
		Entry("an InvalidAMIID code", fmt.Errorf("wrapped, %w", &smithy.GenericAPIError{Code: "InvalidAMIID.Malformed"}), true),
		Entry("IdempotentParameterMismatch", &smithy.GenericAPIError{Code: "IdempotentParameterMismatch"}, false),
		Entry("IncorrectInstanceState", &smithy.GenericAPIError{Code: "IncorrectInstanceState"}, false),
		Entry("InvalidInstanceID.NotFound", &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"}, false),
		Entry("throttling", &smithy.GenericAPIError{Code: "RequestLimitExceeded"}, false),
		Entry("a non-API error", fmt.Errorf("connection reset"), false),
		Entry("nil", nil, false),
	)
})

var _ = Describe("Replace", func() {
	var instanceID, imageID, operationID, token string
	BeforeEach(func() {
		instanceID = fake.InstanceID()
		imageID = fake.ImageID()
		operationID = "operation-" + instanceID
		token = rootvolume.Token(operationID)
	})

	It("should create a task that deletes the old root volume, with the operation's token as client token and tag", func() {
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, map[string]string{
			"kubernetes.io/cluster/" + clusterName: "owned",
			"eks:eks-cluster-name":                 clusterName,
			"karpenter.sh/nodepool":                "default",
			"karpenter.k8s.aws/ec2nodeclass":       "default",
			"team":                                 "a",
			// The token tag is always the operation's
			rootvolume.TokenTagKey: "spoofed",
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(task.ID).ToNot(BeEmpty())
		Expect(task.InstanceID).To(Equal(instanceID))
		Expect(task.ImageID).To(Equal(imageID))
		Expect(task.Token).To(Equal(token))
		Expect(task.Ours()).To(BeTrue())
		Expect(task.State).To(Equal(ec2types.ReplaceRootVolumeTaskStatePending))
		Expect(task.Terminal()).To(BeFalse())

		Expect(fakeEC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Len()).To(Equal(1))
		input := fakeEC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop()
		Expect(aws.ToString(input.InstanceId)).To(Equal(instanceID))
		Expect(aws.ToString(input.ImageId)).To(Equal(imageID))
		Expect(aws.ToBool(input.DeleteReplacedRootVolume)).To(BeTrue())
		Expect(aws.ToString(input.ClientToken)).To(Equal(token))
		Expect(input.SnapshotId).To(BeNil())
		Expect(input.VolumeId).To(BeNil())
		Expect(input.TagSpecifications).To(HaveLen(2))
		Expect(input.TagSpecifications[0].ResourceType).To(Equal(ec2types.ResourceTypeReplaceRootVolumeTask))
		Expect(input.TagSpecifications[1].ResourceType).To(Equal(ec2types.ResourceTypeVolume))
		volumeTags := map[string]string{
			fmt.Sprintf("kubernetes.io/cluster/%s", clusterName): "owned",
			"eks:eks-cluster-name":                               clusterName,
			"karpenter.sh/nodepool":                              "default",
			"karpenter.k8s.aws/ec2nodeclass":                     "default",
			"team":                                               "a",
		}
		toMap := func(tags []ec2types.Tag) map[string]string {
			return lo.SliceToMap(tags, func(t ec2types.Tag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })
		}
		Expect(toMap(input.TagSpecifications[0].Tags)).To(Equal(lo.Assign(volumeTags, map[string]string{rootvolume.TokenTagKey: token})))
		// The replacement root volume gets the instance's launch tags, without the task's token.
		Expect(toMap(input.TagSpecifications[1].Tags)).To(Equal(volumeTags))
		for _, spec := range input.TagSpecifications {
			keys := lo.Map(spec.Tags, func(t ec2types.Tag, _ int) string { return aws.ToString(t.Key) })
			Expect(slices.IsSorted(keys)).To(BeTrue())
		}
		Expect(describeCalls()).To(Equal(0))
	})
	DescribeTable("should return the operation's task in its current state on a retry without starting another",
		func(state ec2types.ReplaceRootVolumeTaskState) {
			created, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(err).ToNot(HaveOccurred())
			fakeEC2API.SetReplaceRootVolumeTaskState(created.ID, state)
			// What a finished task means for the reboot is the caller's decision.
			task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(created.ID))
			Expect(task.State).To(Equal(state))
			out, err := fakeEC2API.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{})
			Expect(err).ToNot(HaveOccurred())
			Expect(out.ReplaceRootVolumeTasks).To(HaveLen(1))
			Expect(describeCalls()).To(Equal(1))
		},
		Entry("pending", ec2types.ReplaceRootVolumeTaskStatePending),
		Entry("in-progress", ec2types.ReplaceRootVolumeTaskStateInProgress),
		Entry("failing", ec2types.ReplaceRootVolumeTaskStateFailing),
		Entry("failing-detached", ec2types.ReplaceRootVolumeTaskState("failing-detached")),
		Entry("succeeded", ec2types.ReplaceRootVolumeTaskStateSucceeded),
		Entry("failed", ec2types.ReplaceRootVolumeTaskStateFailed),
		Entry("failed-detached", ec2types.ReplaceRootVolumeTaskStateFailedDetached),
	)
	It("should create when the instance's other tasks are finished", func() {
		putTask(instanceID, imageID, rootvolume.Token("another-operation"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
		putTask(instanceID, imageID, "", ec2types.ReplaceRootVolumeTaskStateFailed, fakeClock.Now().Add(-time.Hour))
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(task.Token).To(Equal(token))
		Expect(task.State).To(Equal(ec2types.ReplaceRootVolumeTaskStatePending))
		Expect(createCalls()).To(Equal(1))
	})
	It("should return a retryable error when another token's task is active", func() {
		putTask(instanceID, fake.ImageID(), "", ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
		_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("IncorrectInstanceState"))
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
		Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeFalse())
		Expect(describeCalls()).To(Equal(0))
	})
	DescribeTable("should return a retryable error and describe on the next Get when the operation's task has other parameters",
		func(otherImage bool, otherTags map[string]string) {
			// Another leader read the instance before the task existed, so its cache says there is no task.
			other := rootvolume.NewDefaultProvider(ctx, fakeEC2API, fakeClock, clusterName, cache.New(awscache.RootVolumeTasksTTL, awscache.DefaultCleanupInterval),
				cache.New(awscache.RootVolumeSnapshotsTTL, awscache.DefaultCleanupInterval))
			Expect(other.Get(ctx, instanceID)).To(BeNil())
			created, err := provider.Replace(ctx, instanceID, imageID, operationID, map[string]string{"team": "a"})
			Expect(err).ToNot(HaveOccurred())

			_, err = other.Replace(ctx, instanceID, lo.Ternary(otherImage, fake.ImageID(), imageID), operationID, otherTags)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("IdempotentParameterMismatch"))
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
			calls := describeCalls()
			latest, err := other.Get(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(describeCalls()).To(Equal(calls + 1))
			Expect(latest.ID).To(Equal(created.ID))
			Expect(latest.Of(operationID)).To(BeTrue())
		},
		Entry("another image", true, map[string]string{"team": "a"}),
		Entry("other tags", false, map[string]string{"team": "b"}),
	)
	It("should describe on the next Get when a create errors after EC2 started the operation's task", func() {
		Expect(provider.Get(ctx, instanceID)).To(BeNil())
		// The first create reached EC2, but its response was lost, so the retry's error is all Replace sees.
		id := putTask(instanceID, imageID, token, ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
		fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "InternalError", Message: "An internal error has occurred."})
		_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
		calls := describeCalls()
		latest, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		Expect(describeCalls()).To(Equal(calls + 1))
		Expect(latest.ID).To(Equal(id))
		Expect(latest.Of(operationID)).To(BeTrue())
	})
	DescribeTable("should fail the reboot on errors a retry can't fix, naming EC2's code",
		func(code string) {
			fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: code, Message: "nope"})
			_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue(), "expected a NodeRebootFailedError, got %v", err)
			Expect(err.Error()).To(HavePrefix("replacing root volume, " + code + ", "))
			Expect(describeCalls()).To(Equal(0))
		},
		Entry("InvalidParameterValue", "InvalidParameterValue"),
		Entry("InvalidParameterCombination", "InvalidParameterCombination"),
		Entry("InvalidSnapshot.NotFound", "InvalidSnapshot.NotFound"),
		Entry("InvalidAMIID.NotFound", "InvalidAMIID.NotFound"),
		Entry("InvalidAMIID.Malformed", "InvalidAMIID.Malformed"),
		Entry("OperationNotPermitted", "OperationNotPermitted"),
	)
	DescribeTable("should fail the reboot on a denied create, naming the denied action without EC2's raw message",
		func(action, reason, message string) {
			fakeEC2API.DenyReplaceRootVolumeTask(action)
			_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue(), "expected a NodeRebootFailedError, got %v", err)
			Expect(err.Error()).To(Equal("replacing root volume, " + reason + ", " + message))
			Expect(describeCalls()).To(Equal(0))
		},
		Entry("CreateReplaceRootVolumeTask", "ec2:CreateReplaceRootVolumeTask", "CreateReplaceRootVolumeTaskUnauthorized",
			"Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask"),
		Entry("CreateTags on create", "ec2:CreateTags", "CreateTagsUnauthorized",
			"Controller isn't authorized to call ec2:CreateTags to tag the task or its new root volume on create (ec2:CreateAction CreateReplaceRootVolumeTask)"),
	)
	It("should name the create when EC2's denial names no action", func() {
		fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "nope"})
		_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue())
		Expect(err.Error()).To(Equal("replacing root volume, CreateReplaceRootVolumeTaskUnauthorized, Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask"))
	})
	It("should report a terminated instance as not found", func() {
		fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"})
		_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
	})
	DescribeTable("should leave errors a retry can fix to the caller",
		func(err error) {
			fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(err)
			_, out := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(out).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeRebootFailedError(out)).To(BeFalse())
			Expect(corecloudprovider.IsNodeClaimNotFoundError(out)).To(BeFalse())
		},
		Entry("throttling", &smithy.GenericAPIError{Code: "RequestLimitExceeded"}),
		// EC2's query protocol errors carry only a code and a message, never a fault.
		Entry("an internal error", &smithy.GenericAPIError{Code: "InternalError", Message: "An internal error has occurred."}),
		Entry("an unavailable service", &smithy.GenericAPIError{Code: "ServiceUnavailable"}),
		Entry("state change in progress", &smithy.GenericAPIError{Code: "IncorrectState"}),
		Entry("an instance that isn't running", &smithy.GenericAPIError{Code: "IncorrectInstanceState", Message: "Instance is not in the running state."}),
		Entry("the operation's task with other parameters", &smithy.GenericAPIError{Code: "IdempotentParameterMismatch"}),
		Entry("a non-API error", fmt.Errorf("connection reset")),
	)
	It("should create, with its client token, when the role can't describe tasks", func() {
		fakeEC2API.DenyDescribeReplaceRootVolumeTasks(true)
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		// EC2 answers a retry with the same task.
		again, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(again.ID).To(Equal(task.ID))
		Expect(describeCalls()).To(Equal(0))
	})
	It("should keep the created task when a describe that started before the create lists only an older task", func() {
		older := putTask(instanceID, imageID, rootvolume.Token("earlier"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
		stale, _ := fakeEC2API.GetReplaceRootVolumeTask(older)
		created, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Set(&ec2.DescribeReplaceRootVolumeTasksOutput{ReplaceRootVolumeTasks: []ec2types.ReplaceRootVolumeTask{stale}})
		latest, err := provider.Get(ctx, instanceID, rootvolume.SkipCache)
		Expect(err).ToNot(HaveOccurred())
		Expect(latest.ID).To(Equal(created.ID))
	})
	DescribeTable("should treat the created task as the latest whatever start time the create response carries",
		func(start func() *string, staleDescribe bool) {
			older := putTask(instanceID, imageID, rootvolume.Token("earlier"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
			stale, _ := fakeEC2API.GetReplaceRootVolumeTask(older)
			Expect(provider.Get(ctx, instanceID)).To(HaveField("ID", older))
			fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Output.Set(&ec2.CreateReplaceRootVolumeTaskOutput{ReplaceRootVolumeTask: &ec2types.ReplaceRootVolumeTask{
				ReplaceRootVolumeTaskId: aws.String(fake.ReplaceRootVolumeTaskID()),
				InstanceId:              aws.String(instanceID),
				ImageId:                 aws.String(imageID),
				TaskState:               ec2types.ReplaceRootVolumeTaskStatePending,
				StartTime:               start(),
				Tags:                    []ec2types.Tag{{Key: aws.String(rootvolume.TokenTagKey), Value: aws.String(rootvolume.Token(operationID))}},
			}})
			created, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(created.Of(operationID)).To(BeTrue())
			// No local time is stamped on the task: it keeps EC2's start time, or none.
			want, _ := time.Parse(time.RFC3339, aws.ToString(start()))
			Expect(created.StartTime).To(Equal(want))
			latest, err := provider.Get(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(latest.ID).To(Equal(created.ID))
			if !staleDescribe {
				return
			}
			// A describe that started before the create lists only the older, terminal task, which doesn't replace it.
			fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Set(&ec2.DescribeReplaceRootVolumeTasksOutput{ReplaceRootVolumeTasks: []ec2types.ReplaceRootVolumeTask{stale}})
			latest, err = provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			Expect(latest.ID).To(Equal(created.ID))
		},
		Entry("none", func() *string { return nil }, true),
		Entry("one before the cached task's", func() *string {
			return aws.String(fakeClock.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339))
		}, false),
	)
	It("should cache the created task so Get returns it before EC2 lists it", func() {
		created, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Set(&ec2.DescribeReplaceRootVolumeTasksOutput{})
		latest, err := provider.Get(ctx, instanceID, rootvolume.SkipCache)
		Expect(err).ToNot(HaveOccurred())
		Expect(describeCalls()).To(Equal(1))
		Expect(latest).ToNot(BeNil())
		Expect(latest.ID).To(Equal(created.ID))
	})
})

var _ = Describe("Get", func() {
	var instanceID, imageID string
	BeforeEach(func() {
		instanceID = fake.InstanceID()
		imageID = fake.ImageID()
	})

	It("should ignore tasks Karpenter did not create", func() {
		putTask(instanceID, imageID, "", ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		task, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		Expect(task).To(BeNil())
	})
	It("should return Karpenter's task even when a newer untagged task exists", func() {
		ours := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
		putTask(instanceID, fake.ImageID(), "", ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		task, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		Expect(task.ID).To(Equal(ours))
	})
	It("should return the task with the latest start time", func() {
		putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateFailed, fakeClock.Now().Add(-2*time.Hour))
		latest := putTask(instanceID, imageID, rootvolume.Token("b"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
		putTask(instanceID, imageID, rootvolume.Token("c"), ec2types.ReplaceRootVolumeTaskStateFailed, fakeClock.Now().Add(-3*time.Hour))
		task, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		Expect(task.ID).To(Equal(latest))
	})
	It("should serve a terminal task from the cache", func() {
		putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		first, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		Expect(describeCalls()).To(Equal(1))
		second, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		Expect(second).To(Equal(first))
		Expect(describeCalls()).To(Equal(1))
	})
	It("should serve an unfinished task from the cache until SkipCache describes it again", func() {
		id := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
		Expect(provider.Get(ctx, instanceID)).To(HaveField("State", ec2types.ReplaceRootVolumeTaskStateInProgress))
		fakeEC2API.SetReplaceRootVolumeTaskState(id, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		Expect(provider.Get(ctx, instanceID)).To(HaveField("State", ec2types.ReplaceRootVolumeTaskStateInProgress))
		Expect(describeCalls()).To(Equal(1))
		task, err := provider.Get(ctx, instanceID, rootvolume.SkipCache)
		Expect(err).ToNot(HaveOccurred())
		Expect(task.Succeeded()).To(BeTrue())
		Expect(task.CompleteTime.IsZero()).To(BeFalse())
		// The poll refreshed the entry every reader shares.
		Expect(provider.Get(ctx, instanceID)).To(HaveField("State", ec2types.ReplaceRootVolumeTaskStateSucceeded))
		Expect(describeCalls()).To(Equal(2))
	})
	It("should treat unknown states as not terminal", func() {
		putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskState("failing-detached"), fakeClock.Now())
		putTask(instanceID, imageID, rootvolume.Token("b"), ec2types.ReplaceRootVolumeTaskState("some-future-state"), fakeClock.Now().Add(-time.Minute))
		task, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		Expect(task.Terminal()).To(BeFalse())
	})
	It("should return describe errors", func() {
		fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded"})
		task, err := provider.Get(ctx, instanceID)
		Expect(err).To(HaveOccurred())
		Expect(task).To(BeNil())
	})
	Context("cache", func() {
		It("should not describe again while the instance had no task", func() {
			Expect(provider.Get(ctx, instanceID)).To(BeNil())
			Expect(provider.Get(ctx, instanceID)).To(BeNil())
			Expect(describeCalls()).To(Equal(1))
		})
		It("should describe with SkipCache even when the cache holds the instance", func() {
			Expect(provider.Get(ctx, instanceID)).To(BeNil())
			putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStatePending, fakeClock.Now())
			task, err := provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			Expect(task).ToNot(BeNil())
			Expect(describeCalls()).To(Equal(2))
		})
		DescribeTable("should expire an instance's entry after DefaultTTL while its task is unfinished, and after the cache's default otherwise",
			func(state ec2types.ReplaceRootVolumeTaskState, ttl time.Duration) {
				if state != "" {
					putTask(instanceID, imageID, rootvolume.Token("a"), state, fakeClock.Now())
				}
				_, err := provider.Get(ctx, instanceID)
				Expect(err).ToNot(HaveOccurred())
				item, ok := taskCache.Items()[instanceID]
				Expect(ok).To(BeTrue())
				// go-cache expires entries on wall-clock time.
				Expect(item.Expiration).To(BeNumerically("~", time.Now().Add(ttl).UnixNano(), float64(10*time.Second)))
			},
			Entry("no task", ec2types.ReplaceRootVolumeTaskState(""), awscache.RootVolumeTasksTTL),
			Entry("pending", ec2types.ReplaceRootVolumeTaskStatePending, awscache.DefaultTTL),
			Entry("failing-detached", rootvolume.TaskStateFailingDetached, awscache.DefaultTTL),
			Entry("succeeded", ec2types.ReplaceRootVolumeTaskStateSucceeded, awscache.RootVolumeTasksTTL),
			Entry("failed", ec2types.ReplaceRootVolumeTaskStateFailed, awscache.RootVolumeTasksTTL),
		)
		It("should replace the cached absence of a task with the task Karpenter creates", func() {
			Expect(provider.Get(ctx, instanceID)).To(BeNil())
			created, err := provider.Replace(ctx, instanceID, imageID, "op", nil)
			Expect(err).ToNot(HaveOccurred())
			task, err := provider.Get(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(created.ID))
		})
		It("should keep a cached terminal task when a later describe returns it as still running", func() {
			id := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
			Expect(provider.Get(ctx, instanceID)).ToNot(BeNil())
			stale, _ := fakeEC2API.GetReplaceRootVolumeTask(id)
			stale.TaskState = ec2types.ReplaceRootVolumeTaskStateInProgress
			stale.CompleteTime = nil
			fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Set(&ec2.DescribeReplaceRootVolumeTasksOutput{ReplaceRootVolumeTasks: []ec2types.ReplaceRootVolumeTask{stale}})
			task, err := provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			Expect(describeCalls()).To(Equal(2))
			Expect(task.ID).To(Equal(id))
			Expect(task.Succeeded()).To(BeTrue())
		})
		It("should keep a cached failing-detached task when a later describe returns it as still running", func() {
			id := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
			Expect(provider.Get(ctx, instanceID)).ToNot(BeNil())
			stale, _ := fakeEC2API.GetReplaceRootVolumeTask(id)
			fakeEC2API.SetReplaceRootVolumeTaskState(id, rootvolume.TaskStateFailingDetached)
			task, err := provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.Detached()).To(BeTrue())
			fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Set(&ec2.DescribeReplaceRootVolumeTasksOutput{ReplaceRootVolumeTasks: []ec2types.ReplaceRootVolumeTask{stale}})
			task, err = provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.Detached()).To(BeTrue())
			fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Reset()
			_, err = provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "failed_detached"})
		})
		It("should take an unfinished task over a cached terminal one when EC2 lists it without a start time", func() {
			putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
			Expect(provider.Get(ctx, instanceID)).ToNot(BeNil())
			id := fake.ReplaceRootVolumeTaskID()
			fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Set(&ec2.DescribeReplaceRootVolumeTasksOutput{ReplaceRootVolumeTasks: []ec2types.ReplaceRootVolumeTask{{
				ReplaceRootVolumeTaskId: aws.String(id),
				InstanceId:              aws.String(instanceID),
				ImageId:                 aws.String(imageID),
				TaskState:               ec2types.ReplaceRootVolumeTaskStateInProgress,
				Tags:                    []ec2types.Tag{{Key: aws.String(rootvolume.TokenTagKey), Value: aws.String(rootvolume.Token("b"))}},
			}}})
			task, err := provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(id))
		})
	})
	Context("when the role can't describe tasks", func() {
		BeforeEach(func() {
			fakeEC2API.DenyDescribeReplaceRootVolumeTasks(true)
		})
		It("should back off before describing again", func() {
			_, err := provider.Get(ctx, instanceID)
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			_, err = provider.Get(ctx, fake.InstanceID())
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			Expect(describeCalls()).To(Equal(1))
			fakeClock.Step(5 * time.Minute)
			_, err = provider.Get(ctx, instanceID)
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			Expect(describeCalls()).To(Equal(2))
		})
		It("should not serve a task it created from the cache, whose outcome it can't read", func() {
			created, err := provider.Replace(ctx, instanceID, imageID, "op", nil)
			Expect(err).ToNot(HaveOccurred())
			fakeEC2API.SetReplaceRootVolumeTaskState(created.ID, ec2types.ReplaceRootVolumeTaskStateSucceeded)
			_, err = provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			// Once the denial is seen, reads never return the task as still unfinished.
			for range 20 {
				fakeClock.Step(10 * time.Minute)
				_, err := provider.Get(ctx, instanceID)
				Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			}
			fakeEC2API.DenyDescribeReplaceRootVolumeTasks(false)
			fakeClock.Step(5 * time.Minute)
			task, err := provider.Get(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(created.ID))
			Expect(task.Succeeded()).To(BeTrue())
		})
		It("should describe normally once the permission is back", func() {
			_, err := provider.Get(ctx, instanceID)
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			fakeEC2API.DenyDescribeReplaceRootVolumeTasks(false)
			putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
			fakeClock.Step(5 * time.Minute)
			task, err := provider.Get(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task).ToNot(BeNil())
			_, err = provider.Get(ctx, fake.InstanceID())
			Expect(err).ToNot(HaveOccurred())
		})
	})
	It("should coalesce concurrent lookups for many instances into one describe", func() {
		instanceIDs := lo.Times(10, func(int) string { return fake.InstanceID() })
		for _, id := range instanceIDs {
			putTask(id, imageID, rootvolume.Token(id), ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
		}
		var wg sync.WaitGroup
		for _, id := range instanceIDs {
			wg.Go(func() {
				defer GinkgoRecover()
				task, err := provider.Get(ctx, id)
				Expect(err).ToNot(HaveOccurred())
				Expect(task.InstanceID).To(Equal(id))
			})
		}
		wg.Wait()
		Expect(describeCalls()).To(Equal(1))
	})
})

var _ = Describe("Metrics", func() {
	var instanceID, imageID, operationID, token string
	BeforeEach(func() {
		instanceID = fake.InstanceID()
		imageID = fake.ImageID()
		operationID = "operation-" + instanceID
		token = rootvolume.Token(operationID)
	})

	It("should observe a task once when it finishes", func() {
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		_, err = provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "succeeded"})
		Expect(found).To(BeFalse())

		fakeEC2API.SetReplaceRootVolumeTaskState(task.ID, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		for range 3 {
			_, err = provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
		}
		// a retried Replace gets the finished task back and must not observe it again
		_, err = provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "succeeded"})
		ExpectMetricHistogramSampleCountValue("karpenter_cloudprovider_root_volume_replacement_task_duration_seconds", 1, map[string]string{"outcome": "succeeded"})
	})
	DescribeTable("should label the outcome",
		func(state ec2types.ReplaceRootVolumeTaskState, outcome string) {
			id := putTask(instanceID, imageID, token, ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now().Add(-10*time.Minute))
			_, err := provider.Get(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			finish(id, state)
			_, err = provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": outcome})
			metric, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_task_duration_seconds", map[string]string{"outcome": outcome})
			Expect(found).To(BeTrue())
			Expect(metric.Histogram.GetSampleCount()).To(BeNumerically("==", 1))
			Expect(metric.Histogram.GetSampleSum()).To(BeNumerically("==", (5 * time.Minute).Seconds()))
		},
		Entry("succeeded", ec2types.ReplaceRootVolumeTaskStateSucceeded, "succeeded"),
		Entry("failed", ec2types.ReplaceRootVolumeTaskStateFailed, "failed"),
		Entry("failed-detached", ec2types.ReplaceRootVolumeTaskStateFailedDetached, "failed_detached"),
	)
	It("should count a failing-detached task once, as failed_detached, when EC2 later fails it", func() {
		id := putTask(instanceID, imageID, token, ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now().Add(-10*time.Minute))
		_, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		fakeEC2API.SetReplaceRootVolumeTaskState(id, rootvolume.TaskStateFailingDetached)
		for range 2 {
			_, err := provider.Get(ctx, instanceID, rootvolume.SkipCache)
			Expect(err).ToNot(HaveOccurred())
		}
		ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "failed_detached"})
		// No completion time yet, so no duration sample.
		_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_task_duration_seconds", map[string]string{"outcome": "failed_detached"})
		Expect(found).To(BeFalse())

		fakeEC2API.SetReplaceRootVolumeTaskState(id, ec2types.ReplaceRootVolumeTaskStateFailedDetached)
		_, err = provider.Get(ctx, instanceID, rootvolume.SkipCache)
		Expect(err).ToNot(HaveOccurred())
		ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "failed_detached"})
		_, found = FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "failed"})
		Expect(found).To(BeFalse())
	})
	It("should not observe a task first seen finished, as after a restart", func() {
		putTask(instanceID, imageID, token, ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		_, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "succeeded"})
		Expect(found).To(BeFalse())
	})
	It("should not count a finished task again when its entry expires and the instance is described again", func() {
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		fakeEC2API.SetReplaceRootVolumeTaskState(task.ID, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		_, err = provider.Get(ctx, instanceID, rootvolume.SkipCache)
		Expect(err).ToNot(HaveOccurred())
		ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "succeeded"})
		// go-cache expires on wall-clock time, so the expiry is the entry's removal.
		fakeClock.Step(awscache.RootVolumeTasksTTL)
		taskCache.Delete(instanceID)
		for range 2 {
			again, err := provider.Get(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(again.Succeeded()).To(BeTrue())
		}
		Expect(describeCalls()).To(Equal(2))
		ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "succeeded"})
		ExpectMetricHistogramSampleCountValue("karpenter_cloudprovider_root_volume_replacement_task_duration_seconds", 1, map[string]string{"outcome": "succeeded"})
	})
	It("should not observe tasks Karpenter did not create", func() {
		putTask(instanceID, imageID, "", ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		_, err := provider.Get(ctx, instanceID)
		Expect(err).ToNot(HaveOccurred())
		_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "succeeded"})
		Expect(found).To(BeFalse())
	})
})

var _ = Describe("SnapshotsReadable", func() {
	var snapshotAPI *fake.SnapshotAPI

	BeforeEach(func() {
		snapshotAPI = fakeEC2API.Snapshots
	})

	It("should report shared and public snapshots readable and others unreadable, in one call", func() {
		snapshotAPI.SetReadable("snap-shared")
		snapshotAPI.SetPublic("snap-public")
		readable, err := provider.SnapshotsReadable(ctx, []string{"snap-shared", "snap-public", "snap-0123456789abcdef0", "not-a-snap"})
		Expect(err).ToNot(HaveOccurred())
		Expect(readable).To(Equal(map[string]bool{"snap-shared": true, "snap-public": true, "snap-0123456789abcdef0": false, "not-a-snap": false}))
		Expect(snapshotAPI.Calls).To(HaveLen(1))
		input := snapshotAPI.Calls[0]
		// No restorable-by or owner values, so public snapshots are returned too, and no SnapshotIds, which would
		// fail the whole call when one snapshot isn't visible.
		Expect(input.RestorableByUserIds).To(BeEmpty())
		Expect(input.OwnerIds).To(BeEmpty())
		Expect(input.SnapshotIds).To(BeEmpty())
		Expect(input.Filters).To(HaveLen(1))
		Expect(aws.ToString(input.Filters[0].Name)).To(Equal("snapshot-id"))
		Expect(input.Filters[0].Values).To(ConsistOf("snap-shared", "snap-public", "snap-0123456789abcdef0", "not-a-snap"))
	})
	It("should split more than 200 snapshot IDs across calls, filtering by snapshot-id and never listing SnapshotIds", func() {
		ids := lo.Times(201, func(i int) string {
			id := fmt.Sprintf("snap-%03d", i)
			snapshotAPI.SetReadable(id)
			return id
		})
		readable, err := provider.SnapshotsReadable(ctx, ids)
		Expect(err).ToNot(HaveOccurred())
		Expect(readable).To(HaveLen(201))
		for _, id := range ids {
			Expect(readable[id]).To(BeTrue(), "snapshot %s", id)
		}
		Expect(snapshotAPI.Calls).To(HaveLen(2))
		var values []string
		for _, call := range snapshotAPI.Calls {
			Expect(call.SnapshotIds).To(BeEmpty())
			Expect(call.Filters).To(HaveLen(1))
			Expect(aws.ToString(call.Filters[0].Name)).To(Equal("snapshot-id"))
			Expect(len(call.Filters[0].Values)).To(BeNumerically("<=", 200))
			values = append(values, call.Filters[0].Values...)
		}
		Expect(values).To(ConsistOf(ids))
	})
	It("should read every page", func() {
		snapshotAPI.PageSize = 1
		snapshotAPI.SetReadable("snap-a")
		snapshotAPI.SetReadable("snap-b")
		readable, err := provider.SnapshotsReadable(ctx, []string{"snap-a", "snap-b"})
		Expect(err).ToNot(HaveOccurred())
		Expect(readable).To(Equal(map[string]bool{"snap-a": true, "snap-b": true}))
		Expect(snapshotAPI.CallCount()).To(Equal(2))
	})
	It("should cache readable and unreadable results, describing only the snapshots it hasn't cached", func() {
		snapshotAPI.SetReadable("snap-a")
		_, err := provider.SnapshotsReadable(ctx, []string{"snap-a", "snap-b"})
		Expect(err).ToNot(HaveOccurred())
		readable, err := provider.SnapshotsReadable(ctx, []string{"snap-a", "snap-b", "snap-c"})
		Expect(err).ToNot(HaveOccurred())
		Expect(readable).To(Equal(map[string]bool{"snap-a": true, "snap-b": false, "snap-c": false}))
		Expect(snapshotAPI.Calls).To(HaveLen(2))
		Expect(snapshotAPI.Calls[1].Filters[0].Values).To(ConsistOf("snap-c"))
		_, err = provider.SnapshotsReadable(ctx, []string{"snap-a", "snap-b", "snap-c"})
		Expect(err).ToNot(HaveOccurred())
		Expect(snapshotAPI.CallCount()).To(Equal(2))
	})
	It("should describe a snapshot again once its entry expires", func() {
		short := rootvolume.NewDefaultProvider(ctx, fakeEC2API, fakeClock, clusterName, taskCache, cache.New(time.Millisecond, awscache.DefaultCleanupInterval))
		_, err := short.SnapshotsReadable(ctx, []string{"snap-a"})
		Expect(err).ToNot(HaveOccurred())
		// go-cache expires on wall-clock time.
		time.Sleep(5 * time.Millisecond)
		snapshotAPI.SetReadable("snap-a")
		readable, err := short.SnapshotsReadable(ctx, []string{"snap-a"})
		Expect(err).ToNot(HaveOccurred())
		Expect(readable).To(Equal(map[string]bool{"snap-a": true}))
		Expect(snapshotAPI.CallCount()).To(Equal(2))
	})
	It("should return the cached results with the error, and cache nothing new, when a call fails", func() {
		snapshotAPI.SetReadable("snap-a")
		_, err := provider.SnapshotsReadable(ctx, []string{"snap-a"})
		Expect(err).ToNot(HaveOccurred())
		snapshotAPI.Error = fmt.Errorf("throttled")
		readable, err := provider.SnapshotsReadable(ctx, []string{"snap-a", "snap-b"})
		Expect(err).To(MatchError(ContainSubstring("throttled")))
		Expect(readable).To(Equal(map[string]bool{"snap-a": true}))
		snapshotAPI.Error = nil
		snapshotAPI.SetReadable("snap-b")
		readable, err = provider.SnapshotsReadable(ctx, []string{"snap-a", "snap-b"})
		Expect(err).ToNot(HaveOccurred())
		Expect(readable).To(Equal(map[string]bool{"snap-a": true, "snap-b": true}))
		Expect(snapshotAPI.CallCount()).To(Equal(3))
	})
	It("should return an unauthorized error, without caching, when DescribeSnapshots is denied", func() {
		snapshotAPI.Denied = true
		readable, err := provider.SnapshotsReadable(ctx, []string{"snap-a"})
		Expect(awserrors.IsUnauthorizedOperationError(err)).To(BeTrue())
		Expect(readable).To(BeEmpty())
		_, err = provider.SnapshotsReadable(ctx, []string{"snap-a"})
		Expect(awserrors.IsUnauthorizedOperationError(err)).To(BeTrue())
		Expect(snapshotAPI.CallCount()).To(Equal(2))
	})
	It("should describe a snapshot once for concurrent checks", func() {
		snapshotAPI.SetReadable("snap-a")
		var wg sync.WaitGroup
		for range 10 {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				readable, err := provider.SnapshotsReadable(ctx, []string{"snap-a"})
				Expect(err).ToNot(HaveOccurred())
				Expect(readable).To(Equal(map[string]bool{"snap-a": true}))
			}()
		}
		wg.Wait()
		Expect(snapshotAPI.CallCount()).To(Equal(1))
	})
})
