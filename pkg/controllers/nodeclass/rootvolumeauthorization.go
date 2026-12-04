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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	nodeclaimutils "sigs.k8s.io/karpenter/pkg/utils/nodeclaim"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

// maxRootVolumeReplacementCandidates is how many of the EC2NodeClass's instances are described to find a running one.
const maxRootVolumeReplacementCandidates = 50

// rootVolumeReplacementTaskTaggingMessage names the permissions a swap needs when CreateReplaceRootVolumeTask is only
// denied with the task tags.
const rootVolumeReplacementTaskTaggingMessage = "Controller isn't authorized to tag the replace-root-volume-task it creates " +
	"(ec2:CreateTags with ec2:CreateAction=CreateReplaceRootVolumeTask, and ec2:CreateReplaceRootVolumeTask on " +
	"replace-root-volume-task/* with the cluster's request tags)"

// RootVolumeReplacementAuthorization dry runs, for each EC2NodeClass AMI, the calls replacing a root volume with it
// makes. A denied call marks the AMI's in-place upgrade unsupported, so AMI drift to it replaces nodes instead of
// failing every drift check. It only decides between replacing the root volume and replacing the node: it never
// changes Ready, so a missing permission never blocks launches.
type RootVolumeReplacementAuthorization struct {
	kubeClient     client.Client
	cloudProvider  cloudprovider.CloudProvider
	ec2api         sdk.EC2API
	cache          *cache.Cache
	dryRunDisabled bool
}

func NewRootVolumeReplacementAuthorizationReconciler(kubeClient client.Client, cloudProvider cloudprovider.CloudProvider, ec2api sdk.EC2API,
	cache *cache.Cache, dryRunDisabled bool) *RootVolumeReplacementAuthorization {
	return &RootVolumeReplacementAuthorization{
		kubeClient:     kubeClient,
		cloudProvider:  cloudProvider,
		ec2api:         ec2api,
		cache:          cache,
		dryRunDisabled: dryRunDisabled,
	}
}

// authorization is a dry run result. An empty message means the calls are authorized.
type authorization struct {
	message string
}

// Reconcile runs after the AMI reconciler, which sets each AMI's AMI-level in-place upgrade result.
func (r *RootVolumeReplacementAuthorization) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	if nodeClass.AMIDriftPolicy() != v1.AMIDriftPolicyReplaceRootVolume || r.dryRunDisabled || len(nodeClass.Status.AMIs) == 0 {
		return reconcile.Result{}, nil
	}
	denied, err := r.deniedAMIs(ctx, nodeClass)
	if err != nil {
		awaitAuthorization(nodeClass.Status.AMIs)
		return requeueOnTransientError(err)
	}
	for i := range nodeClass.Status.AMIs {
		if message, ok := denied[nodeClass.Status.AMIs[i].ID]; ok {
			nodeClass.Status.AMIs[i].InPlaceUpgrade = &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: message}
		}
	}
	return reconcile.Result{RequeueAfter: requeueAfterTime}, nil
}

// deniedAMIs returns, keyed by AMI ID, the message naming the call the controller isn't authorized to make for a swap to
// that AMI.
func (r *RootVolumeReplacementAuthorization) deniedAMIs(ctx context.Context, nodeClass *v1.EC2NodeClass) (map[string]string, error) {
	nodeClaim, instanceID, err := r.runningInstance(ctx, nodeClass)
	// The CreateReplaceRootVolumeTask statement is scoped by the instance's tags, so the dry runs need an instance. With
	// no running instance there is nothing to swap either, so the AMI-level results stand until one runs.
	if err != nil || nodeClaim == nil {
		return nil, err
	}
	tags, err := utils.GetTags(nodeClass, nodeClaim, options.FromContext(ctx).ClusterName)
	if err != nil {
		// The validation reconciler reports invalid tags, so retrying here adds nothing.
		return nil, reconcile.TerminalError(fmt.Errorf("getting tags, %w", err))
	}
	shared, err := r.sharedAuthorization(ctx, nodeClass, instanceID, tags)
	if err != nil {
		return nil, err
	}
	denied := map[string]string{}
	for _, ami := range nodeClass.Status.AMIs {
		result := shared
		if result.message == "" {
			if result, err = r.amiAuthorization(ctx, nodeClass, instanceID, ami.ID, tags); err != nil {
				return nil, err
			}
		}
		if result.message != "" {
			denied[ami.ID] = result.message
		}
	}
	return denied, nil
}

// awaitAuthorization clears the result of AMIs that pass the AMI-level checks while their authorization isn't known,
// so AMI drift waits for it instead of swapping.
func awaitAuthorization(amis []v1.AMI) {
	for i := range amis {
		if amis[i].InPlaceUpgrade != nil && amis[i].InPlaceUpgrade.Supported {
			amis[i].InPlaceUpgrade = nil
		}
	}
}

func requeueOnTransientError(err error) (reconcile.Result, error) {
	if awserrors.IsRateLimitedError(err) || awserrors.IsServerError(err) {
		return reconcile.Result{Requeue: true}, nil
	}
	return reconcile.Result{}, err
}

// runningInstance returns a NodeClaim on the EC2NodeClass whose instance is running, and that instance's ID.
func (r *RootVolumeReplacementAuthorization) runningInstance(ctx context.Context, nodeClass *v1.EC2NodeClass) (*karpv1.NodeClaim, string, error) {
	nodeClaims, err := nodeclaimutils.ListManaged(ctx, r.kubeClient, r.cloudProvider, nodeclaimutils.ForNodeClass(nodeClass))
	if err != nil {
		return nil, "", fmt.Errorf("listing nodeclaims for nodeclass, %w", err)
	}
	byInstanceID := map[string]*karpv1.NodeClaim{}
	for _, nodeClaim := range nodeClaims {
		if id, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID); err == nil && nodeClaim.DeletionTimestamp.IsZero() {
			byInstanceID[id] = nodeClaim
		}
		// One running instance is enough, so a few candidates keep the filter small.
		if len(byInstanceID) == maxRootVolumeReplacementCandidates {
			break
		}
	}
	if len(byInstanceID) == 0 {
		return nil, "", nil
	}
	out, err := r.ec2api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("instance-id"), Values: lo.Keys(byInstanceID)},
			{Name: aws.String("instance-state-name"), Values: []string{string(ec2types.InstanceStateNameRunning)}},
		},
	})
	if err != nil {
		return nil, "", fmt.Errorf("describing instances, %w", err)
	}
	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			if nodeClaim, ok := byInstanceID[lo.FromPtr(instance.InstanceId)]; ok {
				return nodeClaim, lo.FromPtr(instance.InstanceId), nil
			}
		}
	}
	return nil, "", nil
}

// sharedAuthorization dry runs the calls that don't depend on the AMI: confirming a swap and the snapshot check.
func (r *RootVolumeReplacementAuthorization) sharedAuthorization(ctx context.Context, nodeClass *v1.EC2NodeClass, instanceID string, tags map[string]string) (authorization, error) {
	return r.cached(nodeClass, "", tags, func() (authorization, error) {
		for _, check := range []struct {
			action string
			call   func() error
		}{
			{"ec2:DescribeReplaceRootVolumeTasks", func() error {
				_, err := r.ec2api.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{
					DryRun:  aws.Bool(true),
					Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
				}, noRetry)
				return err
			}},
			{"ec2:DescribeSnapshots", func() error {
				_, err := r.ec2api.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{DryRun: aws.Bool(true)}, noRetry)
				return err
			}},
		} {
			if result, err := dryRun(ctx, check.action, check.call()); err != nil || result.message != "" {
				return result, err
			}
		}
		return authorization{}, nil
	})
}

// amiAuthorization dry runs CreateReplaceRootVolumeTask with the AMI and the task tags. The image statement can be
// scoped (for example by ec2:Owner), so each AMI is checked on its own.
func (r *RootVolumeReplacementAuthorization) amiAuthorization(ctx context.Context, nodeClass *v1.EC2NodeClass, instanceID, imageID string, tags map[string]string) (authorization, error) {
	return r.cached(nodeClass, imageID, tags, func() (authorization, error) {
		createTask := func(tagged bool) error {
			input := &ec2.CreateReplaceRootVolumeTaskInput{
				DryRun:                   aws.Bool(true),
				InstanceId:               aws.String(instanceID),
				ImageId:                  aws.String(imageID),
				DeleteReplacedRootVolume: aws.Bool(true),
			}
			if tagged {
				input.TagSpecifications = []ec2types.TagSpecification{{
					ResourceType: ec2types.ResourceTypeReplaceRootVolumeTask,
					Tags:         utils.EC2MergeTags(tags),
				}}
			}
			_, err := r.ec2api.CreateReplaceRootVolumeTask(ctx, input, noRetry)
			return err
		}
		taggedErr := createTask(true)
		result, err := dryRun(ctx, "ec2:CreateReplaceRootVolumeTask", taggedErr)
		if err != nil || result.message == "" {
			return result, err
		}
		// EC2 denies the whole call when only tagging the task is denied, so a dry run without tags tells them apart.
		if awserrors.IsDryRunError(createTask(false)) {
			_, message := awserrors.ToReasonMessage(taggedErr)
			return authorization{message: fmt.Sprintf("%s: %s", rootVolumeReplacementTaskTaggingMessage, message)}, nil
		}
		return result, nil
	})
}

// cached returns the cached dry run result, or runs the dry runs and caches a result they reached.
func (r *RootVolumeReplacementAuthorization) cached(nodeClass *v1.EC2NodeClass, imageID string, tags map[string]string,
	run func() (authorization, error)) (authorization, error) {
	key := fmt.Sprintf("%s:%016x", nodeClass.Name, lo.Must(hashstructure.Hash([]any{
		"RootVolumeReplacementAuthorization",
		imageID,
		tags,
	}, hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})))
	if val, ok := r.cache.Get(key); ok {
		return val.(authorization), nil
	}
	result, err := run()
	if err != nil {
		return authorization{}, err
	}
	r.cache.SetDefault(key, result)
	return result, nil
}

// Adding NopRetryer to avoid aggressive retry when rate limited
func noRetry(o *ec2.Options) { o.Retryer = aws.NopRetryer{} }

// dryRun turns a dry run's error into a result: authorized on DryRunOperation, a message naming the action on
// UnauthorizedOperation, and an error otherwise.
func dryRun(ctx context.Context, action string, err error) (authorization, error) {
	err = awserrors.IgnoreDryRunError(err)
	if err == nil {
		return authorization{}, nil
	}
	if awserrors.IgnoreUnauthorizedOperationError(err) != nil {
		// Dry run should only ever return UnauthorizedOperation or DryRunOperation so if we receive any other error
		// it would be an unexpected state
		return authorization{}, fmt.Errorf("validating %s authorization, %w", action, err)
	}
	log.FromContext(ctx).Error(err, fmt.Sprintf("unauthorized to call %s", action))
	_, message := awserrors.ToReasonMessage(err)
	return authorization{message: fmt.Sprintf("Controller isn't authorized to call %s: %s", action, message)}, nil
}
