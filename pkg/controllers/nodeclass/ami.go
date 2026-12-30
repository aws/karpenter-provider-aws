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
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
)

type AMI struct {
	amiProvider amifamily.Provider
	clk         clock.Clock
	cm          *pretty.ChangeMonitor
}

func NewAMIReconciler(clk clock.Clock, provider amifamily.Provider) *AMI {
	return &AMI{
		amiProvider: provider,
		clk:         clk,
		cm:          pretty.NewChangeMonitor(),
	}
}

func (a *AMI) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	amis, err := a.amiProvider.List(ctx, nodeClass)
	if err != nil {
		if amifamily.IsAl2DeprecationError(err) || amifamily.IsWS2025UnsupportedVersionError(err) {
			nodeClass.StatusConditions(status.WithClock(a.clk)).SetFalse(v1.ConditionTypeAMIsReady, "UnsupportedAlias", err.Error())
			return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("getting amis, %w", err))
		}
		// The SSM parameters for the alias don't exist. This may be because the alias references an AMI version that
		// doesn't exist, or because the AMIs for the alias haven't been published yet (e.g. a new Kubernetes version).
		// Mark the NodeClass as not ready, but keep retrying so the NodeClass recovers once the AMIs are published.
		if amifamily.IsAMINotFoundForAliasError(err) {
			nodeClass.StatusConditions(status.WithClock(a.clk)).SetFalse(v1.ConditionTypeAMIsReady, "AMINotFound", err.Error())
			return reconcile.Result{}, fmt.Errorf("getting amis, %w", err)
		}
		return reconcile.Result{}, fmt.Errorf("getting amis, %w", err)
	}
	if len(amis) == 0 {
		nodeClass.Status.AMIs = nil
		nodeClass.StatusConditions(status.WithClock(a.clk)).SetFalse(v1.ConditionTypeAMIsReady, "AMINotFound", "AMISelector did not match any AMIs")
		// If users have omitted the necessary tags from their AMIs and later add them, we need to reprocess the information.
		// Returning 'ok' in this case means that the nodeclass will remain in an unready state until the component is restarted.
		return reconcile.Result{RequeueAfter: time.Minute}, nil
	}
	if uniqueAMIs := lo.Uniq(lo.Map(amis, func(a amifamily.AMI, _ int) string {
		return a.AmiID
	})); a.cm.HasChanged(fmt.Sprintf("amis/%s", nodeClass.Name), uniqueAMIs) {
		log.FromContext(ctx).WithValues("ids", uniqueAMIs).V(1).Info("discovered amis")
	}

	// The in-place upgrade result is owned by the InPlaceUpgrade reconciler, which runs next. Carry it over by ID so
	// rebuilding the list doesn't drop it, even if that reconciler fails this round.
	inPlaceUpgrades := lo.SliceToMap(lo.Filter(nodeClass.Status.AMIs, func(ami v1.AMI, _ int) bool {
		return ami.InPlaceUpgrade != nil
	}), func(ami v1.AMI) (string, *v1.InPlaceUpgrade) { return ami.ID, ami.InPlaceUpgrade })
	nodeClass.Status.AMIs = lo.Map(amis, func(ami amifamily.AMI, _ int) v1.AMI {
		reqs := lo.Map(ami.Requirements.NodeSelectorRequirements(), func(item karpv1.NodeSelectorRequirementWithMinValues, _ int) corev1.NodeSelectorRequirement {
			return corev1.NodeSelectorRequirement{
				Key:      item.Key,
				Values:   item.Values,
				Operator: item.Operator,
			}
		})

		sort.Slice(reqs, func(i, j int) bool {
			if len(reqs[i].Key) != len(reqs[j].Key) {
				return len(reqs[i].Key) < len(reqs[j].Key)
			}
			return reqs[i].Key < reqs[j].Key
		})
		return v1.AMI{
			Name:           ami.Name,
			ID:             ami.AmiID,
			Deprecated:     ami.Deprecated,
			Requirements:   reqs,
			InPlaceUpgrade: inPlaceUpgrades[ami.AmiID].DeepCopy(),
		}
	})

	nodeClass.StatusConditions(status.WithClock(a.clk)).SetTrue(v1.ConditionTypeAMIsReady)
	return reconcile.Result{RequeueAfter: 5 * time.Minute}, nil
}
