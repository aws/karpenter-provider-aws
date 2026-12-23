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

package nodeclass

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/karpenter/pkg/events"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
)

const (
	// snapshotReadableTTL keeps snapshot results for about one AMI reconcile period, so sharing changes are picked up.
	snapshotReadableTTL = 5 * time.Minute
	// inPlaceUpgradeRequeue is how soon checks that could not complete are retried.
	inPlaceUpgradeRequeue = time.Minute
	// unknownSinceTTL drops the Unknown start times of a deleted EC2NodeClass. Every reconcile while an AMI is Unknown
	// refreshes it, and it is longer than the grace period, so a live entry never expires.
	unknownSinceTTL = time.Hour
)

// InPlaceUpgradeUnknownGracePeriod is how long an AMI's checks can stay Unknown before they are reported as
// ChecksIncomplete and nodes drifting to it are replaced. It rides out transient EC2 errors without holding AMI drift
// forever.
const InPlaceUpgradeUnknownGracePeriod = 15 * time.Minute

// Messages for an Unknown result, naming the check that couldn't complete. They are fixed strings so a repeated
// failure doesn't rewrite the status.
const (
	inPlaceUpgradeMessageImage          = "describing the AMI failed"
	inPlaceUpgradeMessageImageAbsent    = "the AMI could not be found"
	inPlaceUpgradeMessageSnapshot       = "checking the root snapshot's permissions failed"
	inPlaceUpgradeMessageSnapshotDenied = "not authorized to call ec2:DescribeSnapshots"
)

// InPlaceUpgrade fills status.amis[].inPlaceUpgrade for ReplaceRootVolume EC2NodeClasses. It never sets a condition or
// fails the reconcile, so it can't block launches; a check that can't complete reports Unknown. Permissions are
// reported by InPlaceUpgradeAuthorization.
type InPlaceUpgrade struct {
	clk           clock.Clock
	recorder      events.Recorder
	amiProvider   amifamily.Provider
	ec2api        sdk.EC2API
	snapshotCache *cache.Cache
	// unknownSince maps an EC2NodeClass UID to when each of its AMIs' results became Unknown. It is in memory, so a
	// restart or leader change restarts a grace period that hasn't ended.
	unknownSince *cache.Cache
}

func NewInPlaceUpgradeReconciler(clk clock.Clock, recorder events.Recorder, amiProvider amifamily.Provider, ec2api sdk.EC2API) *InPlaceUpgrade {
	return &InPlaceUpgrade{
		clk:           clk,
		recorder:      recorder,
		amiProvider:   amiProvider,
		ec2api:        ec2api,
		snapshotCache: cache.New(snapshotReadableTTL, time.Minute),
		unknownSince:  cache.New(unknownSinceTTL, time.Minute),
	}
}

// inPlaceCheck is one AMI check. A non-nil result is final for the AMI and ends its checks. retry requeues the
// EC2NodeClass even when the check passed, for a transient failure that a later check covers.
type inPlaceCheck func(ctx context.Context, s *inPlaceScope, image amifamily.AMI) (result *v1.InPlaceUpgrade, retry bool)

// inPlaceScope is built once per reconcile and runs each call the AMIs share at most once.
type inPlaceScope struct {
	nodeClass *v1.EC2NodeClass
	readable  func() (map[string]bool, error)
}

func (u *InPlaceUpgrade) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	if !u.enabled(ctx, nodeClass) || len(nodeClass.Status.AMIs) == 0 {
		u.unknownSince.Delete(string(nodeClass.UID))
		return reconcile.Result{}, nil
	}
	ids := lo.Uniq(lo.Map(nodeClass.Status.AMIs, func(ami v1.AMI, _ int) string { return ami.ID }))
	results := map[string]*v1.InPlaceUpgrade{}
	// The AMI reconciler just listed the EC2NodeClass's AMIs, so this is a cache hit with the same AMIs.
	amis, err := u.amiProvider.List(ctx, nodeClass)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed checking amis for in-place upgrade")
	}
	images := lo.SliceToMap(amis, func(ami amifamily.AMI) (string, amifamily.AMI) { return ami.AmiID, ami })
	s := u.newScope(ctx, nodeClass, lo.FilterMap(ids, func(id string, _ int) (string, bool) {
		return images[id].RootSnapshotID, images[id].RootSnapshotID != ""
	}))
	requeue := false
	for _, id := range ids {
		var retry bool
		if image, ok := images[id]; ok {
			results[id], retry = u.evaluate(ctx, s, image)
		} else {
			results[id], retry = unknown(lo.Ternary(err != nil, inPlaceUpgradeMessageImage, inPlaceUpgradeMessageImageAbsent)), true
		}
		requeue = requeue || retry
	}
	u.apply(nodeClass, results)
	return lo.Ternary(requeue, reconcile.Result{RequeueAfter: inPlaceUpgradeRequeue}, reconcile.Result{}), nil
}

// enabled reports whether the checks run for the EC2NodeClass. When they don't, it clears every result, and warns when
// the action is set but root volume replacement is disabled.
func (u *InPlaceUpgrade) enabled(ctx context.Context, nodeClass *v1.EC2NodeClass) bool {
	gated := !options.ReplaceRootVolumeEnabled(ctx)
	if gated && nodeClass.ReplacesRootVolumeOnAMIDrift() {
		u.recorder.Publish(InPlaceUpgradeInactiveEvent(nodeClass))
	}
	if gated || !nodeClass.ReplacesRootVolumeOnAMIDrift() {
		for i := range nodeClass.Status.AMIs {
			nodeClass.Status.AMIs[i].InPlaceUpgrade = nil
		}
		return false
	}
	return true
}

func (u *InPlaceUpgrade) evaluate(ctx context.Context, s *inPlaceScope, image amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	var requeue bool
	for _, check := range []inPlaceCheck{checkImage, checkSnapshotReadable} {
		result, retry := check(ctx, s, image)
		requeue = requeue || retry
		if result != nil {
			return result, requeue
		}
	}
	return &v1.InPlaceUpgrade{Supported: true}, requeue
}

func (u *InPlaceUpgrade) newScope(ctx context.Context, nodeClass *v1.EC2NodeClass, snapshotIDs []string) *inPlaceScope {
	snapshotIDs = lo.Uniq(snapshotIDs)
	sort.Strings(snapshotIDs)
	s := &inPlaceScope{nodeClass: nodeClass}
	s.readable = sync.OnceValues(func() (map[string]bool, error) {
		readable, err := u.readableSnapshots(ctx, snapshotIDs)
		if err != nil {
			log.FromContext(ctx).Error(err, "failed checking ami snapshots for in-place upgrade")
		}
		return readable, err
	})
	return s
}

func checkImage(_ context.Context, _ *inPlaceScope, image amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	reason := rootvolume.UnsupportedImageReason(image)
	return lo.Ternary(reason != "", unsupported(reason), nil), false
}

// checkSnapshotReadable reports an AMI whose root snapshot the account can't create a volume from, as read with
// DescribeSnapshots. A snapshot that couldn't be checked, including while DescribeSnapshots is denied, is Unknown.
func checkSnapshotReadable(_ context.Context, s *inPlaceScope, image amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	readable, err := s.readable()
	r, ok := readable[image.RootSnapshotID]
	switch {
	case !ok && awserrors.IsUnauthorizedOperationError(err):
		return unknown(inPlaceUpgradeMessageSnapshotDenied), true
	case !ok:
		return unknown(inPlaceUpgradeMessageSnapshot), true
	case !r:
		return unsupported(v1.InPlaceUpgradeReasonSnapshotNotReadable), false
	}
	return nil, false
}

func unsupported(reason v1.InPlaceUpgradeReason) *v1.InPlaceUpgrade {
	return &v1.InPlaceUpgrade{Supported: false, Reason: reason}
}

func unknown(message string) *v1.InPlaceUpgrade {
	return &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonUnknown, Message: message}
}

func (u *InPlaceUpgrade) apply(nodeClass *v1.EC2NodeClass, results map[string]*v1.InPlaceUpgrade) {
	key := string(nodeClass.UID)
	since := map[string]time.Time{}
	if v, ok := u.unknownSince.Get(key); ok {
		since = v.(map[string]time.Time)
	}
	// Rebuilt each time, so AMIs that left Unknown or status.amis are dropped. It is never modified once stored.
	next := map[string]time.Time{}
	for i := range nodeClass.Status.AMIs {
		id := nodeClass.Status.AMIs[i].ID
		current, result := nodeClass.Status.AMIs[i].InPlaceUpgrade, results[id]
		if result != nil && result.Reason == v1.InPlaceUpgradeReasonUnknown {
			next[id] = lo.Ternary(since[id].IsZero(), u.clk.Now(), since[id])
			result = u.checksIncomplete(current, result, next[id])
		}
		if result == nil || current == nil || current.Supported != result.Supported || current.Reason != result.Reason || current.Message != result.Message {
			nodeClass.Status.AMIs[i].InPlaceUpgrade = result.DeepCopy()
		}
	}
	if len(next) == 0 {
		u.unknownSince.Delete(key)
		return
	}
	u.unknownSince.SetDefault(key, next)
}

// checksIncomplete keeps a ChecksIncomplete result while the checks keep failing, even after a restart resets the
// grace period, so a give-up already in status isn't undone.
func (u *InPlaceUpgrade) checksIncomplete(current, result *v1.InPlaceUpgrade, since time.Time) *v1.InPlaceUpgrade {
	if (current == nil || current.Reason != v1.InPlaceUpgradeReasonChecksIncomplete) && u.clk.Since(since) < InPlaceUpgradeUnknownGracePeriod {
		return result
	}
	return &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonChecksIncomplete, Message: result.Message}
}

// readableSnapshots reports, for each snapshot it could check, whether the account can create a volume from it.
// Snapshots missing from the result could not be checked.
func (u *InPlaceUpgrade) readableSnapshots(ctx context.Context, snapshotIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	var misses []string
	for _, id := range snapshotIDs {
		if v, ok := u.snapshotCache.Get(id); ok {
			out[id] = v.(bool)
			continue
		}
		misses = append(misses, id)
	}
	if len(misses) == 0 {
		return out, nil
	}
	found, err := u.describeSnapshots(ctx, misses)
	if err != nil {
		return out, fmt.Errorf("describing snapshots, %w", err)
	}
	for _, id := range misses {
		out[id] = found[id]
		u.snapshotCache.SetDefault(id, found[id])
	}
	return out, nil
}

// describeSnapshots returns the snapshots among snapshotIDs the account can create a volume from. Without owner or
// restorable-by parameters, DescribeSnapshots returns every snapshot the account can create a volume from: its own,
// those shared with it and public ones. The snapshot-id filter drops the ones it can't read from the result, where
// listing them in SnapshotIds would fail the whole call.
func (u *InPlaceUpgrade) describeSnapshots(ctx context.Context, snapshotIDs []string) (map[string]bool, error) {
	found := map[string]bool{}
	for _, chunk := range lo.Chunk(snapshotIDs, 200) {
		paginator := ec2.NewDescribeSnapshotsPaginator(u.ec2api, &ec2.DescribeSnapshotsInput{
			Filters: []ec2types.Filter{{Name: aws.String("snapshot-id"), Values: chunk}},
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			for _, snapshot := range page.Snapshots {
				found[lo.FromPtr(snapshot.SnapshotId)] = true
			}
		}
	}
	return found, nil
}
