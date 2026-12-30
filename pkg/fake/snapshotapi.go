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

package fake

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
)

// SnapshotAPI fakes ec2:DescribeSnapshots. Snapshots maps each snapshot the account can create a volume from to the
// restorable-by values it matches, "self" or "all". Like EC2, a call without restorable-by values returns every visible
// snapshot, and listing an invisible one in SnapshotIds fails the whole call.
type SnapshotAPI struct {
	mu        sync.Mutex
	Snapshots map[string][]string
	Calls     []*ec2.DescribeSnapshotsInput
	Error     error
	// Denied fails every call, dry run or not, with UnauthorizedOperation.
	Denied   bool
	PageSize int
}

// maxSnapshotValues is the most snapshot IDs and filter values a call can carry, counted across both.
const maxSnapshotValues = 200

func NewSnapshotAPI() *SnapshotAPI {
	return &SnapshotAPI{Snapshots: map[string][]string{}}
}

func (s *SnapshotAPI) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Snapshots = map[string][]string{}
	s.Calls = nil
	s.Error = nil
	s.Denied = false
	s.PageSize = 0
}

func (s *SnapshotAPI) SetReadable(snapshotID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Snapshots[snapshotID] = []string{"self"}
}

// SetPublic makes the snapshot public, which lets every account create a volume from it.
func (s *SnapshotAPI) SetPublic(snapshotID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Snapshots[snapshotID] = []string{"all"}
}

func (s *SnapshotAPI) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Calls)
}

//nolint:gocyclo
func (s *SnapshotAPI) DescribeSnapshots(_ context.Context, input *ec2.DescribeSnapshotsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSnapshotsOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Calls = append(s.Calls, input)
	if s.Error != nil {
		return nil, s.Error
	}
	if s.Denied {
		return nil, unauthorizedOperation("ec2:DescribeSnapshots", "*")
	}
	if lo.FromPtr(input.DryRun) {
		return nil, &smithy.GenericAPIError{Code: "DryRunOperation", Message: "Request would have succeeded, but DryRun flag is set."}
	}
	if n := len(input.SnapshotIds) + lo.SumBy(input.Filters, func(f ec2types.Filter) int { return len(f.Values) }); n > maxSnapshotValues {
		return nil, &smithy.GenericAPIError{Code: "InvalidParameterValue", Message: fmt.Sprintf("The request has %d values, more than the limit of %d.", n, maxSnapshotValues)}
	}
	for _, id := range input.SnapshotIds {
		if _, ok := s.Snapshots[id]; !ok {
			return nil, &smithy.GenericAPIError{Code: "InvalidSnapshot.NotFound", Message: fmt.Sprintf("The snapshot '%s' does not exist.", id)}
		}
	}
	var ids []string
	for _, f := range input.Filters {
		if aws.ToString(f.Name) == "snapshot-id" {
			ids = append(ids, f.Values...)
		}
	}
	ids = append(ids, input.SnapshotIds...)
	out := &ec2.DescribeSnapshotsOutput{}
	for _, id := range lo.Uniq(ids) {
		restorableBy, ok := s.Snapshots[id]
		if !ok {
			continue
		}
		if len(input.RestorableByUserIds) > 0 && !lo.SomeBy(input.RestorableByUserIds, func(u string) bool { return slices.Contains(restorableBy, u) }) {
			continue
		}
		out.Snapshots = append(out.Snapshots, ec2types.Snapshot{SnapshotId: aws.String(id)})
	}
	return s.page(out, aws.ToString(input.NextToken))
}

// page cuts out the page that starts at the offset in token, when PageSize is set.
func (s *SnapshotAPI) page(out *ec2.DescribeSnapshotsOutput, token string) (*ec2.DescribeSnapshotsOutput, error) {
	if s.PageSize <= 0 {
		return out, nil
	}
	start := 0
	if token != "" {
		if _, err := fmt.Sscanf(token, "%d", &start); err != nil {
			return nil, &smithy.GenericAPIError{Code: "InvalidParameterValue", Message: fmt.Sprintf("invalid next token %q", token)}
		}
	}
	end := min(start+s.PageSize, len(out.Snapshots))
	if end < len(out.Snapshots) {
		out.NextToken = aws.String(fmt.Sprintf("%d", end))
	}
	out.Snapshots = out.Snapshots[min(start, end):end]
	return out, nil
}
