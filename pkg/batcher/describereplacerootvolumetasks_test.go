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

package batcher_test

import (
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"

	"github.com/aws/karpenter-provider-aws/pkg/batcher"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("DescribeReplaceRootVolumeTasks Batcher", func() {
	var b *batcher.DescribeReplaceRootVolumeTasksBatcher

	storeTask := func(taskID, instanceID string) {
		fakeEC2API.ReplaceRootVolumeTasks.Store(taskID, ec2types.ReplaceRootVolumeTask{
			ReplaceRootVolumeTaskId: aws.String(taskID),
			InstanceId:              aws.String(instanceID),
			TaskState:               ec2types.ReplaceRootVolumeTaskStateSucceeded,
		})
	}
	instanceInput := func(instanceID string) *ec2.DescribeReplaceRootVolumeTasksInput {
		return &ec2.DescribeReplaceRootVolumeTasksInput{
			Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
		}
	}
	taskIDs := func(out *ec2.DescribeReplaceRootVolumeTasksOutput) []string {
		return lo.Map(out.ReplaceRootVolumeTasks, func(task ec2types.ReplaceRootVolumeTask, _ int) string {
			return lo.FromPtr(task.ReplaceRootVolumeTaskId)
		})
	}

	BeforeEach(func() {
		fakeEC2API.Reset()
		b = batcher.NewDescribeReplaceRootVolumeTasksBatcher(ctx, fakeEC2API)
	})

	It("should merge concurrent requests into one call and return each caller only its instance's tasks", func() {
		storeTask("replacevol-1a", "i-1")
		storeTask("replacevol-1b", "i-1")
		storeTask("replacevol-2a", "i-2")
		storeTask("replacevol-4a", "i-4")
		expected := map[string][]string{
			"i-1": {"replacevol-1a", "replacevol-1b"},
			"i-2": {"replacevol-2a"},
			"i-3": nil,
		}
		instanceIDs := []string{"i-1", "i-1", "i-2", "i-3"}

		var wg sync.WaitGroup
		for _, instanceID := range instanceIDs {
			wg.Go(func() {
				defer GinkgoRecover()
				out, err := b.DescribeReplaceRootVolumeTasks(ctx, instanceInput(instanceID))
				Expect(err).ToNot(HaveOccurred())
				if expected[instanceID] == nil {
					Expect(out.ReplaceRootVolumeTasks).To(BeEmpty())
				} else {
					Expect(taskIDs(out)).To(ConsistOf(expected[instanceID]))
				}
			})
		}
		wg.Wait()

		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(1))
		call := fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Pop()
		Expect(call.Filters).To(HaveLen(1))
		Expect(lo.FromPtr(call.Filters[0].Name)).To(Equal("instance-id"))
		Expect(call.Filters[0].Values).To(ConsistOf("i-1", "i-2", "i-3"))
		Expect(lo.FromPtr(call.MaxResults)).To(BeNumerically("==", 50))
	})
	It("should page through more than 50 tasks", func() {
		for i := range 60 {
			storeTask(fmt.Sprintf("replacevol-1-%02d", i), "i-1")
		}
		for i := range 30 {
			storeTask(fmt.Sprintf("replacevol-2-%02d", i), "i-2")
		}

		var wg sync.WaitGroup
		for instanceID, count := range map[string]int{"i-1": 60, "i-2": 30} {
			wg.Go(func() {
				defer GinkgoRecover()
				out, err := b.DescribeReplaceRootVolumeTasks(ctx, instanceInput(instanceID))
				Expect(err).ToNot(HaveOccurred())
				Expect(out.ReplaceRootVolumeTasks).To(HaveLen(count))
				for _, task := range out.ReplaceRootVolumeTasks {
					Expect(lo.FromPtr(task.InstanceId)).To(Equal(instanceID))
				}
			})
		}
		wg.Wait()

		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(2))
	})
	It("should return the error to every caller when the call fails", func() {
		fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(fmt.Errorf("error"))

		var wg sync.WaitGroup
		for _, instanceID := range []string{"i-1", "i-2", "i-3"} {
			wg.Go(func() {
				defer GinkgoRecover()
				_, err := b.DescribeReplaceRootVolumeTasks(ctx, instanceInput(instanceID))
				Expect(err).To(HaveOccurred())
			})
		}
		wg.Wait()

		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(1))
	})
	DescribeTable("should reject a request that doesn't name exactly one instance",
		func(input *ec2.DescribeReplaceRootVolumeTasksInput) {
			_, err := b.DescribeReplaceRootVolumeTasks(ctx, input)
			Expect(err).To(HaveOccurred())
			Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
		},
		Entry("no filters", &ec2.DescribeReplaceRootVolumeTasksInput{}),
		Entry("two filters", &ec2.DescribeReplaceRootVolumeTasksInput{Filters: []ec2types.Filter{
			{Name: aws.String("instance-id"), Values: []string{"i-1"}},
			{Name: aws.String("instance-id"), Values: []string{"i-2"}},
		}}),
		Entry("another filter", &ec2.DescribeReplaceRootVolumeTasksInput{Filters: []ec2types.Filter{
			{Name: aws.String("replace-root-volume-task-id"), Values: []string{"replacevol-1"}},
		}}),
		Entry("two instances", &ec2.DescribeReplaceRootVolumeTasksInput{Filters: []ec2types.Filter{
			{Name: aws.String("instance-id"), Values: []string{"i-1", "i-2"}},
		}}),
		Entry("no instances", &ec2.DescribeReplaceRootVolumeTasksInput{Filters: []ec2types.Filter{
			{Name: aws.String("instance-id")},
		}}),
	)
})
