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
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/samber/lo"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
)

// maxReplaceRootVolumeTasksFilterValues is the most filter values EC2 accepts in one DescribeReplaceRootVolumeTasks
// call, counted across all filters. EC2 rejects the 201st with InvalidParameterValue; the API reference publishes no
// limit.
const maxReplaceRootVolumeTasksFilterValues = 200

type DescribeReplaceRootVolumeTasksBatcher struct {
	batcher *Batcher[ec2.DescribeReplaceRootVolumeTasksInput, ec2.DescribeReplaceRootVolumeTasksOutput]
}

func NewDescribeReplaceRootVolumeTasksBatcher(ctx context.Context, ec2api sdk.EC2API) *DescribeReplaceRootVolumeTasksBatcher {
	options := Options[ec2.DescribeReplaceRootVolumeTasksInput, ec2.DescribeReplaceRootVolumeTasksOutput]{
		Name:          "describe_replace_root_volume_tasks",
		IdleTimeout:   100 * time.Millisecond,
		MaxTimeout:    1 * time.Second,
		MaxItems:      maxReplaceRootVolumeTasksFilterValues,
		RequestHasher: OneBucketHasher[ec2.DescribeReplaceRootVolumeTasksInput],
		BatchExecutor: execDescribeReplaceRootVolumeTasksBatch(ec2api),
	}
	return &DescribeReplaceRootVolumeTasksBatcher{batcher: NewBatcher(ctx, options)}
}

// DescribeReplaceRootVolumeTasks takes a single instance-id filter with a single value and returns that instance's tasks.
func (b *DescribeReplaceRootVolumeTasksBatcher) DescribeReplaceRootVolumeTasks(ctx context.Context, input *ec2.DescribeReplaceRootVolumeTasksInput) (*ec2.DescribeReplaceRootVolumeTasksOutput, error) {
	if len(input.Filters) != 1 || aws.ToString(input.Filters[0].Name) != "instance-id" || len(input.Filters[0].Values) != 1 {
		return nil, serrors.Wrap(fmt.Errorf("expected to receive a single instance-id filter value"), "filter-count", len(input.Filters))
	}
	result := b.batcher.Add(ctx, input)
	return result.Output, result.Err
}

func execDescribeReplaceRootVolumeTasksBatch(ec2api sdk.EC2API) BatchExecutor[ec2.DescribeReplaceRootVolumeTasksInput, ec2.DescribeReplaceRootVolumeTasksOutput] {
	return func(ctx context.Context, inputs []*ec2.DescribeReplaceRootVolumeTasksInput) []Result[ec2.DescribeReplaceRootVolumeTasksOutput] {
		instanceID := func(input *ec2.DescribeReplaceRootVolumeTasksInput, _ int) string { return input.Filters[0].Values[0] }
		var tasks []ec2types.ReplaceRootVolumeTask
		errs := map[string]error{}
		var mu sync.Mutex
		// MaxItems is a soft limit, so a batch can hold more instances than one call accepts
		for _, chunk := range lo.Chunk(lo.Uniq(lo.Map(inputs, instanceID)), maxReplaceRootVolumeTasksFilterValues) {
			out, err := describeReplaceRootVolumeTasks(ctx, ec2api, chunk...)
			if len(chunk) == 1 || !awserrors.IsInvalidParameterValue(err) {
				// Every caller in the chunk gets the error, since a partial result would read as "no task"
				tasks = append(tasks, out...)
				for _, id := range lo.Ternary(err != nil, chunk, nil) {
					errs[id] = err
				}
				continue
			}
			// EC2 fails the whole call when it can't decode one instance ID, so describe each one on its own and only
			// the caller with that ID gets the error
			var wg sync.WaitGroup
			for _, id := range chunk {
				wg.Go(func() {
					out, err := describeReplaceRootVolumeTasks(ctx, ec2api, id)
					mu.Lock()
					defer mu.Unlock()
					tasks = append(tasks, out...)
					if err != nil {
						errs[id] = err
					}
				})
			}
			wg.Wait()
		}
		tasksByInstance := lo.GroupBy(tasks, func(t ec2types.ReplaceRootVolumeTask) string { return aws.ToString(t.InstanceId) })
		return lo.Map(inputs, func(input *ec2.DescribeReplaceRootVolumeTasksInput, i int) Result[ec2.DescribeReplaceRootVolumeTasksOutput] {
			if err, ok := errs[instanceID(input, i)]; ok {
				return Result[ec2.DescribeReplaceRootVolumeTasksOutput]{Err: err}
			}
			return Result[ec2.DescribeReplaceRootVolumeTasksOutput]{Output: &ec2.DescribeReplaceRootVolumeTasksOutput{
				ReplaceRootVolumeTasks: append([]ec2types.ReplaceRootVolumeTask{}, tasksByInstance[instanceID(input, i)]...),
			}}
		})
	}
}

// describeReplaceRootVolumeTasks pages every task of instanceIDs, returning none on error.
func describeReplaceRootVolumeTasks(ctx context.Context, ec2api sdk.EC2API, instanceIDs ...string) ([]ec2types.ReplaceRootVolumeTask, error) {
	var tasks []ec2types.ReplaceRootVolumeTask
	paginator := ec2.NewDescribeReplaceRootVolumeTasksPaginator(ec2api, &ec2.DescribeReplaceRootVolumeTasksInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: instanceIDs}},
	})
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describing replace root volume tasks, %w", err)
		}
		tasks = append(tasks, output.ReplaceRootVolumeTasks...)
	}
	return tasks, nil
}
