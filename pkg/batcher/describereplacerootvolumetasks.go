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

package batcher

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
)

const (
	// replaceRootVolumeTasksInstanceIDFilter is the only filter DescribeReplaceRootVolumeTasks takes.
	replaceRootVolumeTasksInstanceIDFilter = "instance-id"
	// maxReplaceRootVolumeTasksPerPage is the most tasks DescribeReplaceRootVolumeTasks returns per page.
	maxReplaceRootVolumeTasksPerPage = 50
)

type DescribeReplaceRootVolumeTasksBatcher struct {
	batcher *Batcher[ec2.DescribeReplaceRootVolumeTasksInput, ec2.DescribeReplaceRootVolumeTasksOutput]
}

func NewDescribeReplaceRootVolumeTasksBatcher(ctx context.Context, ec2api sdk.EC2API) *DescribeReplaceRootVolumeTasksBatcher {
	options := Options[ec2.DescribeReplaceRootVolumeTasksInput, ec2.DescribeReplaceRootVolumeTasksOutput]{
		Name:          "describe_replace_root_volume_tasks",
		IdleTimeout:   100 * time.Millisecond,
		MaxTimeout:    1 * time.Second,
		MaxItems:      200,
		RequestHasher: OneBucketHasher[ec2.DescribeReplaceRootVolumeTasksInput],
		BatchExecutor: execDescribeReplaceRootVolumeTasksBatch(ec2api),
	}
	return &DescribeReplaceRootVolumeTasksBatcher{batcher: NewBatcher(ctx, options)}
}

// DescribeReplaceRootVolumeTasks returns every task of one instance, named by the input's only filter, instance-id.
func (b *DescribeReplaceRootVolumeTasksBatcher) DescribeReplaceRootVolumeTasks(ctx context.Context, input *ec2.DescribeReplaceRootVolumeTasksInput) (*ec2.DescribeReplaceRootVolumeTasksOutput, error) {
	if len(input.Filters) != 1 || lo.FromPtr(input.Filters[0].Name) != replaceRootVolumeTasksInstanceIDFilter || len(input.Filters[0].Values) != 1 {
		return nil, fmt.Errorf("expected a single instance-id filter with a single instance")
	}
	result := b.batcher.Add(ctx, input)
	return result.Output, result.Err
}

// execDescribeReplaceRootVolumeTasksBatch describes the tasks of every instance in the batch with one paged call and
// splits them by instance. A failed call fails every request in the batch, since the call covers all their instances.
func execDescribeReplaceRootVolumeTasksBatch(ec2api sdk.EC2API) BatchExecutor[ec2.DescribeReplaceRootVolumeTasksInput, ec2.DescribeReplaceRootVolumeTasksOutput] {
	return func(ctx context.Context, inputs []*ec2.DescribeReplaceRootVolumeTasksInput) []Result[ec2.DescribeReplaceRootVolumeTasksOutput] {
		instanceIDs := lo.Uniq(lo.Map(inputs, func(input *ec2.DescribeReplaceRootVolumeTasksInput, _ int) string {
			return input.Filters[0].Values[0]
		}))
		tasks := map[string][]ec2types.ReplaceRootVolumeTask{}
		pager := ec2.NewDescribeReplaceRootVolumeTasksPaginator(ec2api, &ec2.DescribeReplaceRootVolumeTasksInput{
			Filters:    []ec2types.Filter{{Name: aws.String(replaceRootVolumeTasksInstanceIDFilter), Values: instanceIDs}},
			MaxResults: aws.Int32(maxReplaceRootVolumeTasksPerPage),
		})
		for pager.HasMorePages() {
			out, err := pager.NextPage(ctx)
			if err != nil {
				return lo.Map(inputs, func(_ *ec2.DescribeReplaceRootVolumeTasksInput, _ int) Result[ec2.DescribeReplaceRootVolumeTasksOutput] {
					return Result[ec2.DescribeReplaceRootVolumeTasksOutput]{Err: err}
				})
			}
			for _, task := range out.ReplaceRootVolumeTasks {
				tasks[lo.FromPtr(task.InstanceId)] = append(tasks[lo.FromPtr(task.InstanceId)], task)
			}
		}
		return lo.Map(inputs, func(input *ec2.DescribeReplaceRootVolumeTasksInput, _ int) Result[ec2.DescribeReplaceRootVolumeTasksOutput] {
			return Result[ec2.DescribeReplaceRootVolumeTasksOutput]{Output: &ec2.DescribeReplaceRootVolumeTasksOutput{
				ReplaceRootVolumeTasks: tasks[input.Filters[0].Values[0]],
			}}
		})
	}
}
