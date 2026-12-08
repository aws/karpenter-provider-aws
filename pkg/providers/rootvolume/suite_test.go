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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/test"
	"github.com/aws/karpenter-provider-aws/pkg/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var env *coretest.Environment
var awsEnv *test.Environment

const instanceID = "i-0123456789abcdef0"

func TestAPIs(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "RootVolumeProvider")
}

var _ = BeforeSuite(func() {
	env = coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithCRDs(v1alpha1.CRDs...))
	ctx = options.ToContext(ctx, test.Options())
	awsEnv = test.NewEnvironment(ctx, env)
})

var _ = AfterSuite(func() {
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = BeforeEach(func() {
	awsEnv.Reset()
	rootvolume.TasksTotal.Reset()
})

var _ = AfterEach(func() {
	ExpectCleanedUp(ctx, env.Client)
})

var tags = map[string]string{"kubernetes.io/cluster/test-cluster": "owned", "karpenter.sh/nodepool": "default"}

func storeTask(id, imageID string, state ec2types.ReplaceRootVolumeTaskState, start time.Time) {
	storeInstanceTask(instanceID, id, imageID, state, start, tags)
}

func storeInstanceTask(instanceID, id, imageID string, state ec2types.ReplaceRootVolumeTaskState, start time.Time, tags map[string]string) {
	awsEnv.EC2API.ReplaceRootVolumeTasks.Store(id, ec2types.ReplaceRootVolumeTask{
		ReplaceRootVolumeTaskId: lo.ToPtr(id),
		InstanceId:              lo.ToPtr(instanceID),
		ImageId:                 lo.ToPtr(imageID),
		TaskState:               state,
		StartTime:               lo.ToPtr(start.UTC().Format(time.RFC3339)),
		Tags:                    utils.EC2MergeTags(tags),
	})
}

func describeCalls() int {
	return awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()
}

var _ = Describe("RootVolumeProvider", func() {
	Context("Replace", func() {
		It("should create a task that restores the root volume from the AMI and deletes the replaced volume", func() {
			task, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ImageID).To(Equal("ami-new"))
			Expect(task.Finished()).To(BeFalse())
			input := awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop()
			Expect(lo.FromPtr(input.InstanceId)).To(Equal(instanceID))
			Expect(lo.FromPtr(input.ImageId)).To(Equal("ami-new"))
			Expect(lo.FromPtr(input.DeleteReplacedRootVolume)).To(BeTrue())
		})
		It("should tag the task with the tags Karpenter puts on its instances", func() {
			_, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).ToNot(HaveOccurred())
			input := awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop()
			Expect(input.TagSpecifications).To(HaveLen(1))
			Expect(input.TagSpecifications[0].ResourceType).To(Equal(ec2types.ResourceTypeReplaceRootVolumeTask))
			Expect(input.TagSpecifications[0].Tags).To(ConsistOf(utils.EC2MergeTags(tags)))
		})
		It("should create a task when the instance's unfinished task belongs to another cluster", func() {
			storeInstanceTask(instanceID, "replacevol-other", "ami-old", ec2types.ReplaceRootVolumeTaskStateInProgress, time.Now(), map[string]string{"kubernetes.io/cluster/other-cluster": "owned"})
			task, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).ToNot(Equal("replacevol-other"))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))
		})
		It("should pass the SHA-256 of the operation ID as the client token", func() {
			operationID := "4a1b6d2e-7c3f-4e5a-9b8c-0d1e2f3a4b5c-1763596800000000000-0c8f6a2b-5d4e-4f3a-8b7c-6d5e4f3a2b1c"
			_, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", operationID, tags)
			Expect(err).ToNot(HaveOccurred())
			sum := sha256.Sum256([]byte(operationID))
			token := lo.FromPtr(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop().ClientToken)
			Expect(token).To(Equal(hex.EncodeToString(sum[:])))
			Expect(token).To(HaveLen(64))
		})
		DescribeTable("should wait for an unfinished task instead of creating another",
			func(state ec2types.ReplaceRootVolumeTaskState) {
				storeTask("replacevol-running", "ami-old", state, time.Now())
				task, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
				Expect(err).ToNot(HaveOccurred())
				Expect(task.ID).To(Equal("replacevol-running"))
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			},
			Entry("pending", ec2types.ReplaceRootVolumeTaskStatePending),
			Entry("in-progress", ec2types.ReplaceRootVolumeTaskStateInProgress),
			Entry("failing", ec2types.ReplaceRootVolumeTaskStateFailing),
		)
		It("should create a task when the latest task finished", func() {
			storeTask("replacevol-done", "ami-old", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now())
			task, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).ToNot(Equal("replacevol-done"))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))
		})
		It("should create a task when describing tasks is denied", func() {
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"})
			_, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).ToNot(HaveOccurred())
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))
		})
		It("should not create a task when the task lookup fails", func() {
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(fmt.Errorf("unavailable"))
			_, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).To(HaveOccurred())
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
		})
		It("should describe the instance's tasks before creating one, even when a task is cached", func() {
			storeTask("replacevol-running", "ami-old", ec2types.ReplaceRootVolumeTaskStateInProgress, time.Now())
			_, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			storeTask("replacevol-running", "ami-old", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now())
			task, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).ToNot(Equal("replacevol-running"))
			Expect(describeCalls()).To(Equal(2))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))
		})
		It("should fail the reboot when EC2 rejects the task", func() {
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "IncorrectState"})
			_, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(cloudprovider.IsNodeRebootFailedError(err)).To(BeTrue())
		})
		It("should return a NodeClaimNotFoundError when the instance is gone", func() {
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"})
			_, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(cloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
		})
		DescribeTable("should return a retryable error when EC2 can't take the call right now",
			func(err error) {
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(err)
				_, err = awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
				Expect(err).To(HaveOccurred())
				Expect(cloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
				Expect(cloudprovider.IsNodeClaimNotFoundError(err)).To(BeFalse())
			},
			Entry("throttled", &smithy.GenericAPIError{Code: "RequestLimitExceeded"}),
			Entry("internal error", &smithy.GenericAPIError{Code: "InternalError"}),
			Entry("unavailable", &smithy.GenericAPIError{Code: "Unavailable"}),
			Entry("service unavailable", &smithy.GenericAPIError{Code: "ServiceUnavailable"}),
			Entry("server fault", &smithy.GenericAPIError{Code: "SomethingBroke", Fault: smithy.FaultServer}),
			Entry("not an API error", fmt.Errorf("connection reset")),
		)
	})
	Context("LatestTask", func() {
		It("should return nil when the instance has no task", func() {
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task).To(BeNil())
		})
		It("should return the most recently started task", func() {
			storeTask("replacevol-old", "ami-old", ec2types.ReplaceRootVolumeTaskStateFailed, time.Now().Add(-time.Hour))
			storeTask("replacevol-new", "ami-new", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now())
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal("replacevol-new"))
			Expect(task.Succeeded()).To(BeTrue())
		})
		It("should ignore tasks without this cluster's tag", func() {
			storeInstanceTask(instanceID, "replacevol-manual", "ami-new", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now(), nil)
			storeInstanceTask(instanceID, "replacevol-other", "ami-new", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now(), map[string]string{"kubernetes.io/cluster/test-cluster": "shared"})
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task).To(BeNil())
		})
		It("should treat a denied task lookup as no task, since repair reboots don't need the permission", func() {
			storeTask("replacevol-1", "ami-new", ec2types.ReplaceRootVolumeTaskStateInProgress, time.Now())
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation"})
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task).To(BeNil())
		})
		It("should return an error when the task lookup fails for another reason", func() {
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(fmt.Errorf("unavailable"))
			_, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).To(HaveOccurred())
		})
		It("should describe the instances of concurrent lookups in one call", func() {
			storeInstanceTask("i-11111111111111111", "replacevol-1", "ami-new", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now(), tags)
			storeInstanceTask("i-22222222222222222", "replacevol-2", "ami-new", ec2types.ReplaceRootVolumeTaskStateInProgress, time.Now(), tags)
			expected := map[string]string{"i-11111111111111111": "replacevol-1", "i-22222222222222222": "replacevol-2", instanceID: ""}
			var wg sync.WaitGroup
			for id, taskID := range expected {
				wg.Go(func() {
					defer GinkgoRecover()
					task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, id)
					Expect(err).ToNot(HaveOccurred())
					if taskID == "" {
						Expect(task).To(BeNil())
					} else {
						Expect(task.ID).To(Equal(taskID))
					}
				})
			}
			wg.Wait()
			Expect(describeCalls()).To(Equal(1))
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Pop().Filters[0].Values).To(ConsistOf(lo.Keys(expected)))
		})
		It("should page through the tasks 50 at a time", func() {
			for i := range 60 {
				storeTask(fmt.Sprintf("replacevol-%02d", i), "ami-old", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now().Add(time.Duration(i-60)*time.Minute))
			}
			storeTask("replacevol-latest", "ami-new", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now())
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal("replacevol-latest"))
			Expect(describeCalls()).To(Equal(2))
			Expect(lo.FromPtr(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Pop().MaxResults)).To(BeNumerically("==", 50))
		})
		It("should read an instance without a task from the cache", func() {
			_, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			storeTask("replacevol-new", "ami-new", ec2types.ReplaceRootVolumeTaskStateInProgress, time.Now())
			awsEnv.Clock.Step(time.Minute)
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task).To(BeNil())
			Expect(describeCalls()).To(Equal(1))
		})
		It("should never describe a finished task again", func() {
			storeTask("replacevol-done", "ami-new", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now())
			_, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			awsEnv.Clock.Step(time.Hour)
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal("replacevol-done"))
			Expect(describeCalls()).To(Equal(1))
		})
		It("should read an unfinished task from the cache until it is 15s old", func() {
			storeTask("replacevol-running", "ami-new", ec2types.ReplaceRootVolumeTaskStateInProgress, time.Now())
			_, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			storeTask("replacevol-running", "ami-new", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now())

			awsEnv.Clock.Step(14 * time.Second)
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.Finished()).To(BeFalse())
			Expect(describeCalls()).To(Equal(1))

			awsEnv.Clock.Step(time.Second)
			task, err = awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.Succeeded()).To(BeTrue())
			Expect(describeCalls()).To(Equal(2))
		})
		It("should read a task it just created from the cache", func() {
			_, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).ToNot(HaveOccurred())
			calls := describeCalls()
			task, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.Finished()).To(BeFalse())
			Expect(describeCalls()).To(Equal(calls))
		})
		It("should count a task once, when it is first seen finished", func() {
			task, err := awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-new", "op-1", tags)
			Expect(err).ToNot(HaveOccurred())
			storeTask(task.ID, "ami-new", ec2types.ReplaceRootVolumeTaskStateInProgress, task.StartTime)
			awsEnv.Clock.Step(time.Minute)
			task, err = awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.State).To(Equal(ec2types.ReplaceRootVolumeTaskStateInProgress))
			_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"state": "failed-detached"})
			Expect(found).To(BeFalse())

			storeTask(task.ID, "ami-new", ec2types.ReplaceRootVolumeTaskStateFailedDetached, task.StartTime)
			awsEnv.Clock.Step(time.Minute)
			task, err = awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			Expect(task.Failed()).To(BeTrue())
			ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"state": "failed-detached"})

			awsEnv.Clock.Step(time.Minute)
			_, err = awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			_, err = awsEnv.RootVolumeProvider.Replace(ctx, instanceID, "ami-newer", "op-2", tags)
			Expect(err).ToNot(HaveOccurred())
			ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"state": "failed-detached"})
		})
		It("should not count a task that was first seen finished", func() {
			storeTask("replacevol-done", "ami-new", ec2types.ReplaceRootVolumeTaskStateSucceeded, time.Now())
			_, err := awsEnv.RootVolumeProvider.LatestTask(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"state": "succeeded"})
			Expect(found).To(BeFalse())
		})
	})
})
