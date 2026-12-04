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
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
)

type AMI struct {
	amiProvider        amifamily.Provider
	rootVolumeProvider rootvolume.Provider
	clk                clock.Clock
	cm                 *pretty.ChangeMonitor
}

func NewAMIReconciler(clk clock.Clock, provider amifamily.Provider, rootVolumeProvider rootvolume.Provider) *AMI {
	return &AMI{
		amiProvider:        provider,
		rootVolumeProvider: rootVolumeProvider,
		clk:                clk,
		cm:                 pretty.NewChangeMonitor(),
	}
}

func (a *AMI) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	amis, err := a.amiProvider.List(ctx, nodeClass)
	if err != nil {
		if amifamily.IsAl2DeprecationError(err) || amifamily.IsWS2025UnsupportedVersionError(err) {
			nodeClass.StatusConditions(status.WithClock(a.clk)).SetFalse(v1.ConditionTypeAMIsReady, "UnsupportedAlias", err.Error())
			return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("getting amis, %w", err))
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
	inPlaceUpgrades, inPlaceUpgradesErr := a.inPlaceUpgrades(ctx, nodeClass, amis)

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
			InPlaceUpgrade: inPlaceUpgrades[ami.AmiID],
		}
	})

	nodeClass.StatusConditions(status.WithClock(a.clk)).SetTrue(v1.ConditionTypeAMIsReady)
	return reconcile.Result{RequeueAfter: 5 * time.Minute}, inPlaceUpgradesErr
}

// inPlaceUpgrades runs the AMI-level in-place upgrade checks on every reconcile, since snapshot sharing and product
// codes can change outside Karpenter. When the checks fail to run, the AMIs keep their last results.
func (a *AMI) inPlaceUpgrades(ctx context.Context, nodeClass *v1.EC2NodeClass, amis amifamily.AMIs) (map[string]*v1.InPlaceUpgrade, error) {
	if nodeClass.AMIDriftPolicy() != v1.AMIDriftPolicyReplaceRootVolume {
		return nil, nil
	}
	inPlaceUpgrades, err := a.rootVolumeProvider.InPlaceUpgrades(ctx, amis)
	if err != nil {
		previous := lo.SliceToMap(nodeClass.Status.AMIs, func(ami v1.AMI) (string, *v1.InPlaceUpgrade) {
			return ami.ID, ami.InPlaceUpgrade
		})
		// The root volume replacement authorization reconciler reports a denied snapshot check on every AMI.
		if awserrors.IsUnauthorizedOperationError(err) {
			return previous, nil
		}
		return previous, fmt.Errorf("checking in-place upgrade support, %w", err)
	}
	return inPlaceUpgrades, nil
}
