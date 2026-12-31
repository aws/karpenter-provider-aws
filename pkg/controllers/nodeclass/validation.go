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
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/serrors"
	"github.com/awslabs/operatorpkg/status"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	nodepoolutils "sigs.k8s.io/karpenter/pkg/utils/nodepool"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	kubeletcel "github.com/aws/karpenter-provider-aws/pkg/cel"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype"
	"github.com/aws/karpenter-provider-aws/pkg/providers/launchtemplate"
	"github.com/aws/karpenter-provider-aws/pkg/providers/nvidiadra"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	requeueAfterTime                                      = 10 * time.Minute
	ConditionReasonCreateFleetAuthFailed                  = "CreateFleetAuthCheckFailed"
	ConditionReasonCreateLaunchTemplateAuthFailed         = "CreateLaunchTemplateAuthCheckFailed"
	ConditionReasonRunInstancesAuthFailed                 = "RunInstancesAuthCheckFailed"
	ConditionReasonInstanceProfileNotFound                = "InstanceProfileNotFound"
	ConditionReasonDependenciesNotReady                   = "DependenciesNotReady"
	ConditionReasonTagValidationFailed                    = "TagValidationFailed"
	ConditionReasonInvalidKubeletConfiguration            = "InvalidKubeletConfiguration"
	ConditionReasonKubeletExpressionInvalid               = "KubeletExpressionInvalid"
	ConditionReasonKubeletExpressionEvalFailed            = "KubeletExpressionEvaluationFailed"
	ConditionReasonNodeClassCELDisabled                   = "NodeClassCELDisabled"
	ConditionReasonInvalidBlockDeviceMappings             = "InvalidBlockDeviceMappings"
	ConditionReasonBlockDeviceMappingExpressionInvalid    = "BlockDeviceMappingExpressionInvalid"
	ConditionReasonBlockDeviceMappingExpressionEvalFailed = "BlockDeviceMappingExpressionEvaluationFailed"
	ConditionReasonUnsupportedKubeletConfiguration        = "UnsupportedKubeletConfiguration"
	ConditionReasonDryRunDisabled                         = "DryRunDisabled"
	ConditionReasonUserDataTooLarge                       = "UserDataSizeLimitExceeded"
	ConditionReasonConsumableCapacityInvalid              = "NVIDIAConsumableCapacityInvalid"
	ConditionReasonDRADisabled                            = "DRADisabled"
)

// launchTemplateNotFoundRequeueAfter spaces out retries, since each creates a launch template
const launchTemplateNotFoundRequeueAfter = 30 * time.Second

// maxRunInstancesDryRunTypes caps the RunInstances dry runs when some instance types are denied.
const maxRunInstancesDryRunTypes = 3

var ValidationConditionMessages = map[string]string{
	ConditionReasonCreateFleetAuthFailed:          "Controller isn't authorized to call ec2:CreateFleet",
	ConditionReasonCreateLaunchTemplateAuthFailed: "Controller isn't authorized to call ec2:CreateLaunchTemplate",
	ConditionReasonRunInstancesAuthFailed:         "Controller isn't authorized to call ec2:RunInstances",
	ConditionReasonUserDataTooLarge:               "ec2:CreateLaunchTemplate rejected the rendered user data as too large",
}

// validationCacheEntry stores a failed validation result with both the condition reason and the
// enriched message derived from the AWS error, so cached results can reproduce the same condition.
type validationCacheEntry struct {
	reason  string
	message string
}

type Validation struct {
	kubeClient             client.Client
	cloudProvider          cloudprovider.CloudProvider
	recorder               events.Recorder
	ec2api                 sdk.EC2API
	amiResolver            amifamily.Resolver
	instanceTypeProvider   instancetype.Provider
	launchTemplateProvider launchtemplate.Provider
	cache                  *cache.Cache
	clk                    clock.Clock
	celEnv                 *kubeletcel.CELEnvironment
	dryRunDisabled         bool
}

func NewValidationReconciler(
	clk clock.Clock,
	kubeClient client.Client,
	cloudProvider cloudprovider.CloudProvider,
	recorder events.Recorder,
	ec2api sdk.EC2API,
	amiResolver amifamily.Resolver,
	instanceTypeProvider instancetype.Provider,
	launchTemplateProvider launchtemplate.Provider,
	cache *cache.Cache,
	celEnv *kubeletcel.CELEnvironment,
	dryRunDisabled bool,
) *Validation {
	return &Validation{
		kubeClient:             kubeClient,
		cloudProvider:          cloudProvider,
		recorder:               recorder,
		ec2api:                 ec2api,
		amiResolver:            amiResolver,
		instanceTypeProvider:   instanceTypeProvider,
		launchTemplateProvider: launchTemplateProvider,
		cache:                  cache,
		clk:                    clk,
		celEnv:                 celEnv,
		dryRunDisabled:         dryRunDisabled,
	}
}

// nolint:gocyclo,staticcheck
func (v *Validation) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	// A NodeClass that uses AL2023 requires the cluster CIDR for launching nodes.
	// To allow Karpenter to be used for Non-EKS clusters, resolving the Cluster CIDR
	// will not be done at startup but instead in a reconcile loop.
	if nodeClass.AMIFamily() == v1.AMIFamilyAL2023 {
		if err := v.launchTemplateProvider.ResolveClusterCIDR(ctx); err != nil {
			if awserrors.IsServerError(err) {
				return reconcile.Result{Requeue: true}, nil
			}
			nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
				v1.ConditionTypeValidationSucceeded,
				"ClusterCIDRResolutionFailed",
				"Failed to detect the cluster CIDR",
			)
			return reconcile.Result{}, fmt.Errorf("failed to detect the cluster CIDR, %w", err)
		}
	}

	// spec.kubelet is an open map the API server can't validate, so this is the only structural check
	// it gets. ValidationSucceeded is a required condition, so a failure here blocks node launch
	// rather than letting configuration the kubelet would refuse reach an instance.
	// See v1.ValidateKubeletConfig. This runs first because it's expression-aware -- it accepts a CEL
	// expression in maxPods/kubeReserved/systemReserved and only rejects malformed shapes -- so the
	// gate and per-instance-type checks below see a structurally valid config.
	if errs := v1.ValidateKubeletConfig(nodeClass.Spec.Kubelet); len(errs) > 0 {
		messages := make([]string, 0, len(errs))
		for _, e := range errs {
			messages = append(messages, e.Error())
		}
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonInvalidKubeletConfiguration,
			strings.Join(messages, "; "),
		)
		return reconcile.Result{}, nil
	}

	// A decode failure here means ValidateKubeletConfig accepted a config ParseKubeletConfig can't read,
	// which the "ValidateKubeletConfig/ParseKubeletConfig invariant" specs in pkg/apis/v1 exist to prevent.
	// Checked rather than assumed because ParseKubeletConfig returns a partially populated config
	// alongside the error, so ignoring it would validate a config that isn't the user's and could mark
	// the NodeClass Ready with fields silently missing.
	parsedKubelet, err := v1.ParseKubeletConfig(nodeClass.Spec.Kubelet)
	if err != nil {
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonInvalidKubeletConfiguration,
			fmt.Sprintf("parsing spec.kubelet, %s", err),
		)
		return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("parsing spec.kubelet, %w", err))
	}
	// The CRD schema can't gate expressions itself, since it has no view of operator flags. Reject here so a
	// NodeClass carrying an expression goes NotReady rather than silently launching nodes with the AMI family
	// defaults the user didn't ask for.
	if (parsedKubelet.HasExpressions() || nodeClass.HasVolumeSizeExpressions()) && !options.FromContext(ctx).FeatureGates.NodeClassCEL {
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonNodeClassCELDisabled,
			"spec.kubelet or spec.blockDeviceMappings contains a CEL expression, but the NodeClassCEL feature gate is disabled",
		)
		return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("NodeClassCEL expressions are disabled"))
	}

	if err := validateKubeletExpressions(v.celEnv, parsedKubelet); err != nil {
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonKubeletExpressionInvalid,
			err.Error(),
		)
		return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("validating kubelet expressions, %w", err))
	}

	if err := validateBlockDeviceMappings(nodeClass.Spec.BlockDeviceMappings); err != nil {
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonInvalidBlockDeviceMappings,
			err.Error(),
		)
		return reconcile.Result{}, nil
	}

	for _, bdm := range nodeClass.Spec.BlockDeviceMappings {
		if bdm == nil || !bdm.EBS.HasVolumeSizeExpression() {
			continue
		}
		if err := v.celEnv.ValidateExpression(*bdm.EBS.VolumeSize); err != nil {
			nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
				v1.ConditionTypeValidationSucceeded,
				ConditionReasonBlockDeviceMappingExpressionInvalid,
				err.Error(),
			)
			return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("validating volumeSize CEL expression for device %q, %w", lo.FromPtr(bdm.DeviceName), err))
		}
	}

	// Reject kubelet fields the NodeClass' AMI family won't apply. Without this they'd be dropped
	// silently at bootstrap, launching a node that lacks the configuration the user set.
	if err := validateKubeletFieldsSupported(nodeClass, parsedKubelet); err != nil {
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonUnsupportedKubeletConfiguration,
			err.Error(),
		)
		return reconcile.Result{}, reconcile.TerminalError(err)
	}

	// The consumable capacity annotation is free-form, so this is the only check it gets. Karpenter can't
	// read what the NVIDIA DRA driver is actually configured with, so a value it can't parse is taken as
	// a configuration mistake rather than guessed at: blocking launch beats sizing every GPU node wrong.
	if value, ok := nodeClass.Annotations[v1.AnnotationNVIDIAConsumableCapacity]; ok {
		mode, err := nvidiadra.ParseConsumableCapacity(value)
		if err != nil {
			nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
				v1.ConditionTypeValidationSucceeded,
				ConditionReasonConsumableCapacityInvalid,
				fmt.Sprintf("annotation %s, %s", v1.AnnotationNVIDIAConsumableCapacity, err),
			)
			return reconcile.Result{}, nil
		}
		// Only a sharing mode depends on the gate. An empty or "disabled" value asks for nothing Karpenter would
		// ignore, so it shouldn't block launches just because the gate is off.
		if mode != nil && !options.FromContext(ctx).FeatureGates.DRANVIDIAGPU {
			nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
				v1.ConditionTypeValidationSucceeded,
				ConditionReasonDRADisabled,
				fmt.Sprintf("annotation %s enables GPU sharing, but the DRANVIDIAGPU feature gate is disabled", v1.AnnotationNVIDIAConsumableCapacity),
			)
			return reconcile.Result{}, nil
		}
	}

	if _, ok := lo.Find(v.requiredConditions(), func(cond string) bool {
		return nodeClass.StatusConditions(status.WithClock(v.clk)).Get(cond).IsFalse()
	}); ok {
		// If any of the required status conditions are false, we know validation will fail regardless of the other values.
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonDependenciesNotReady,
			"Awaiting AMI, Instance Profile, Security Group, and Subnet resolution",
		)
		return reconcile.Result{RequeueAfter: requeueAfterTime}, nil
	}
	if _, ok := lo.Find(v.requiredConditions(), func(cond string) bool {
		return nodeClass.StatusConditions(status.WithClock(v.clk)).Get(cond).IsUnknown()
	}); ok {
		// If none of the status conditions are false, but at least one is unknown, we should also consider the validation
		// state to be unknown. Once all required conditions collapse to a true or false state, we can test validation.
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetUnknownWithReason(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonDependenciesNotReady,
			"Awaiting AMI, Instance Profile, Security Group, and Subnet resolution",
		)
		return reconcile.Result{RequeueAfter: requeueAfterTime}, nil
	}

	// Evaluate the kubelet CEL expressions against every known instance type. This catches per-instance-type evaluation failures
	// (eval errors, negative results, int32 overflow) that the compile-only check above cannot, surfacing
	// them on the status instead of silently misconfiguring nodes at resolution time.
	if err := v.instanceTypeProvider.ValidateKubeletExpressions(ctx, nodeClass); err != nil {
		// An empty instance-type cache is a transient readiness condition (e.g. before the first instance-type
		// refresh completes), not a per-expression evaluation failure. Requeue instead of marking the NodeClass
		// invalid with a TerminalError, which would leave a valid NodeClass stuck false with no requeue.
		if errors.Is(err, instancetype.ErrInstanceTypesNotHydrated) {
			return reconcile.Result{Requeue: true}, nil
		}
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonKubeletExpressionEvalFailed,
			err.Error(),
		)
		return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("evaluating kubelet expressions, %w", err))
	}

	if err := v.instanceTypeProvider.ValidateBlockDeviceMappingExpressions(ctx, nodeClass); err != nil {
		if errors.Is(err, instancetype.ErrInstanceTypesNotHydrated) {
			return reconcile.Result{Requeue: true}, nil
		}
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
			v1.ConditionTypeValidationSucceeded,
			ConditionReasonBlockDeviceMappingExpressionEvalFailed,
			err.Error(),
		)
		return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("evaluating CEL volumeSize expressions, %w", err))
	}

	nodeClaim := &karpv1.NodeClaim{
		Spec: karpv1.NodeClaimSpec{
			NodeClassRef: &karpv1.NodeClassReference{
				Name: nodeClass.Name,
			},
		},
	}
	tags, err := utils.GetTags(nodeClass, nodeClaim, options.FromContext(ctx).ClusterName)
	if err != nil {
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(v1.ConditionTypeValidationSucceeded, ConditionReasonTagValidationFailed, err.Error())
		return reconcile.Result{}, reconcile.TerminalError(fmt.Errorf("validating tags, %w", err))
	}

	if val, ok := v.cache.Get(v.cacheKey(nodeClass, tags)); ok {
		// We still update the status condition even if it's cached since we may have had a conflict error previously
		entry := val.(validationCacheEntry)
		if entry.reason == "" {
			nodeClass.StatusConditions(status.WithClock(v.clk)).SetTrue(v1.ConditionTypeValidationSucceeded)
		} else {
			nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
				v1.ConditionTypeValidationSucceeded,
				entry.reason,
				entry.message,
			)
		}
		return reconcile.Result{RequeueAfter: requeueAfterTime}, nil
	}

	if v.dryRunDisabled {
		nodeClass.StatusConditions(status.WithClock(v.clk)).SetTrue(v1.ConditionTypeValidationSucceeded)
		v.cache.SetDefault(v.cacheKey(nodeClass, tags), validationCacheEntry{})
		return reconcile.Result{RequeueAfter: requeueAfterTime}, nil
	}

	launchTemplate, instanceTypes, result, err := v.validateCreateLaunchTemplateAuthorization(ctx, nodeClass, nodeClaim, tags)
	if err != nil || !lo.IsEmpty(result) {
		return result, err
	}

	result, err = v.validateCreateFleetAuthorization(ctx, nodeClass, tags, launchTemplate)
	if err != nil || !lo.IsEmpty(result) {
		return result, err
	}

	result, err = v.validateRunInstancesAuthorization(ctx, nodeClass, tags, launchTemplate, instanceTypes)
	if err != nil || !lo.IsEmpty(result) {
		return result, err
	}

	v.cache.SetDefault(v.cacheKey(nodeClass, tags), validationCacheEntry{})
	nodeClass.StatusConditions(status.WithClock(v.clk)).SetTrue(v1.ConditionTypeValidationSucceeded)
	return reconcile.Result{RequeueAfter: requeueAfterTime}, nil
}

func (v *Validation) updateCacheOnFailure(nodeClass *v1.EC2NodeClass, tags map[string]string, failureReason string, reasonMessage string) {
	message := fmt.Sprintf("%s: %s", ValidationConditionMessages[failureReason], reasonMessage)
	v.cache.SetDefault(v.cacheKey(nodeClass, tags), validationCacheEntry{
		reason:  failureReason,
		message: message,
	})
	nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
		v1.ConditionTypeValidationSucceeded,
		failureReason,
		message,
	)
}

//nolint:staticcheck
func (v *Validation) validateCreateLaunchTemplateAuthorization(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	nodeClaim *karpv1.NodeClaim,
	tags map[string]string,
) (launchTemplate *launchtemplate.LaunchTemplate, instanceTypes []*cloudprovider.InstanceType, result reconcile.Result, err error) {
	nodePools, err := nodepoolutils.ListManaged(ctx, v.kubeClient, v.cloudProvider, nodepoolutils.ForNodeClass(nodeClass))
	if err != nil {
		return nil, nil, reconcile.Result{}, fmt.Errorf("listing nodepools for nodeclass, %w", err)
	}
	instanceTypes, err = v.getPrioritizedInstanceTypes(ctx, nodeClass, nodePools)
	if err != nil {
		return nil, nil, reconcile.Result{}, fmt.Errorf("generating options, %w", err)
	}
	if len(instanceTypes) == 0 {
		return nil, nil, reconcile.Result{}, fmt.Errorf("no compatible instance types found for nodeclass and its nodepools")
	}
	// pass 1 instance type in EnsureAll to only create 1 launch template
	tenancyType := getTenancyType(nodePools)

	launchTemplates, err := v.launchTemplateProvider.EnsureAll(ctx, nodeClass, nodeClaim, instanceTypes[:1], karpv1.CapacityTypeOnDemand, tags, string(tenancyType))
	if err != nil {
		if awserrors.IsRateLimitedError(err) || awserrors.IsServerError(err) {
			return nil, nil, reconcile.Result{Requeue: true}, nil
		}
		if awserrors.IsUserDataTooLarge(err) {
			log.FromContext(ctx).Error(err, "ec2:CreateLaunchTemplate rejected the rendered user data as exceeding the size limit")
			_, reasonMessage := awserrors.ToReasonMessage(err)
			v.updateCacheOnFailure(nodeClass, tags, ConditionReasonUserDataTooLarge, reasonMessage)
			return nil, nil, reconcile.Result{RequeueAfter: requeueAfterTime}, nil
		}
		if awserrors.IgnoreUnauthorizedOperationError(err) != nil {
			// We should only ever receive UnauthorizedOperation so if we receive any other error it would be an unexpected state
			return nil, nil, reconcile.Result{}, fmt.Errorf("validating ec2:CreateLaunchTemplate authorization, %w", err)
		}
		log.FromContext(ctx).Error(err, "unauthorized to call ec2:CreateLaunchTemplate")
		_, reasonMessage := awserrors.ToReasonMessage(err)
		v.updateCacheOnFailure(nodeClass, tags, ConditionReasonCreateLaunchTemplateAuthFailed, reasonMessage)
		return nil, nil, reconcile.Result{RequeueAfter: requeueAfterTime}, nil
	}
	// this case should never occur as we ensure instance types are compatible with AMI
	if len(launchTemplates) == 0 {
		return nil, nil, reconcile.Result{}, fmt.Errorf("no compatible launch templates created")
	}
	return launchTemplates[0], instanceTypes, reconcile.Result{}, nil
}

//nolint:staticcheck
func (v *Validation) validateCreateFleetAuthorization(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	tags map[string]string,
	launchTemplate *launchtemplate.LaunchTemplate,
) (result reconcile.Result, err error) {
	fleetLaunchTemplateConfig := getFleetLaunchTemplateConfig(nodeClass, launchTemplate)
	createFleetInput := instance.NewCreateFleetInputBuilder(karpv1.CapacityTypeOnDemand, tags, fleetLaunchTemplateConfig).Build(ctx, nil)
	createFleetInput.DryRun = lo.ToPtr(true)
	// Adding NopRetryer to avoid aggressive retry when rate limited
	if _, err := v.ec2api.CreateFleet(ctx, createFleetInput, func(o *ec2.Options) {
		o.Retryer = aws.NopRetryer{}
	}); awserrors.IgnoreDryRunError(err) != nil {
		if awserrors.IsRateLimitedError(err) || awserrors.IsServerError(err) {
			return reconcile.Result{Requeue: true}, nil
		}
		if awserrors.IgnoreUnauthorizedOperationError(err) != nil {
			// Dry run should only ever return UnauthorizedOperation or DryRunOperation so if we receive any other error
			// it would be an unexpected state
			return reconcile.Result{}, fmt.Errorf("validating ec2:CreateFleet authorization, %w", err)
		}
		log.FromContext(ctx).Error(err, "unauthorized to call ec2:CreateFleet")
		_, reasonMessage := awserrors.ToReasonMessage(err)
		v.updateCacheOnFailure(nodeClass, tags, ConditionReasonCreateFleetAuthFailed, reasonMessage)
		return reconcile.Result{RequeueAfter: requeueAfterTime}, nil
	}
	return reconcile.Result{}, nil
}

//nolint:staticcheck
func (v *Validation) validateRunInstancesAuthorization(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	tags map[string]string,
	launchTemplate *launchtemplate.LaunchTemplate,
	instanceTypes []*cloudprovider.InstanceType,
) (result reconcile.Result, err error) {
	// A policy can deny only some instance types (for example an SCP that denies large sizes), and the
	// UnauthorizedOperation error does not say which part of the request was denied. When the first type is
	// denied, try a few more from other families before failing the whole NodeClass.
	var deniedInstanceTypes []string
	var firstDenialErr error
	for i, instanceType := range getRunInstancesCandidates(nodeClass, launchTemplate, instanceTypes) {
		err = v.dryRunRunInstances(ctx, nodeClass, tags, launchTemplate, instanceType)
		if err == nil {
			if len(deniedInstanceTypes) > 0 {
				log.FromContext(ctx).WithValues("denied-instance-types", deniedInstanceTypes, "allowed-instance-type", instanceType).
					Info("ec2:RunInstances dry run was denied for some instance types but allowed for another one")
				v.recorder.Publish(RunInstancesDeniedForInstanceTypesEvent(nodeClass, deniedInstanceTypes, instanceType))
			}
			return reconcile.Result{}, nil
		}
		if !awserrors.IsUnauthorizedOperationError(err) {
			// A retried type can be unsupported on its own, for example when it is not offered in the subnet zones.
			// Skip it and keep the denial of the first type. Any other error is handled as usual, so it is not cached.
			if i > 0 && isUnsupportedError(err) {
				log.FromContext(ctx).V(1).WithValues("instance-type", instanceType).Info("skipping instance type in ec2:RunInstances dry run", "error", err.Error())
				continue
			}
			return v.handleRunInstancesError(ctx, nodeClass, launchTemplate, err)
		}
		deniedInstanceTypes = append(deniedInstanceTypes, instanceType)
		if firstDenialErr == nil {
			firstDenialErr = err
		}
	}
	log.FromContext(ctx).WithValues("instance-types", deniedInstanceTypes).Error(firstDenialErr, "unauthorized to call ec2:RunInstances")
	_, reasonMessage := awserrors.ToReasonMessage(firstDenialErr)
	v.updateCacheOnFailure(nodeClass, tags, ConditionReasonRunInstancesAuthFailed, reasonMessage)
	return reconcile.Result{RequeueAfter: requeueAfterTime}, nil
}

// dryRunRunInstances returns nil when the dry run succeeds in any subnet, otherwise the error from the first subnet.
func (v *Validation) dryRunRunInstances(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	tags map[string]string,
	launchTemplate *launchtemplate.LaunchTemplate,
	instanceType string,
) error {
	// We use the first subnet's error to determine the outcome. Mixed-error scenarios across subnets
	// are unlikely in practice since authorization policies are not subnet-specific, and transient
	// failures on individual subnets are already handled by the early-exit-on-success pattern.
	var firstSubnetErr error
	for i, subnet := range nodeClass.Status.Subnets {
		runInstancesInput := getRunInstancesInput(tags, launchTemplate, instanceType, amifamily.ResolveNetworkInterfaces(nodeClass.Spec.NetworkInterfaces), &subnet)
		if _, err := v.ec2api.RunInstances(ctx, runInstancesInput, func(o *ec2.Options) {
			// Adding NopRetryer to avoid aggressive retry when rate limited
			o.Retryer = aws.NopRetryer{}
		}); awserrors.IgnoreDryRunError(err) != nil {
			if i == 0 {
				firstSubnetErr = err
			}
		} else {
			// if any of them succeed, we can exit early
			return nil
		}
	}
	return firstSubnetErr
}

//nolint:staticcheck
func (v *Validation) handleRunInstancesError(
	ctx context.Context,
	nodeClass *v1.EC2NodeClass,
	launchTemplate *launchtemplate.LaunchTemplate,
	err error,
) (reconcile.Result, error) {
	if awserrors.IsLaunchTemplateNotFound(err) {
		// Unlike a CreateFleet dry run, this one checks the template exists; drop it so the requeue creates another
		v.launchTemplateProvider.InvalidateCache(ctx, launchTemplate.Name, launchTemplate.ID)
		return reconcile.Result{RequeueAfter: launchTemplateNotFoundRequeueAfter}, nil
	}
	if awserrors.IsInstanceProfileNotFound(err) {
		// When spec.instanceProfile is explicitly set, surface the error for visibility but don't
		// cache it — the profile may be created concurrently and could be an eventual consistency issue
		if nodeClass.Spec.InstanceProfile != nil {
			nodeClass.StatusConditions(status.WithClock(v.clk)).SetFalse(
				v1.ConditionTypeValidationSucceeded,
				ConditionReasonInstanceProfileNotFound,
				fmt.Sprintf("Instance profile %q not found", lo.FromPtr(nodeClass.Spec.InstanceProfile)),
			)
		}
		// If we get InstanceProfile NotFound, but we have a resolved instance profile in the status,
		// this means there is most likely an eventual consistency issue and we just need to requeue
		return reconcile.Result{Requeue: true}, nil
	}
	if awserrors.IsRateLimitedError(err) || awserrors.IsServerError(err) {
		return reconcile.Result{Requeue: true}, nil
	}
	// Dry run should only ever return UnauthorizedOperation or DryRunOperation so if we receive any other error
	// it would be an unexpected state
	return reconcile.Result{}, fmt.Errorf("validating ec2:RunInstances authorization, %w", err)
}

func isUnsupportedError(err error) bool {
	apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
	return ok && apiErr.ErrorCode() == "Unsupported"
}

// getRunInstancesCandidates returns the instance types to dry run, cheapest first: the one in the launch template,
// then up to maxRunInstancesDryRunTypes-1 more that use the same AMI and come from other instance families.
func getRunInstancesCandidates(nodeClass *v1.EC2NodeClass, launchTemplate *launchtemplate.LaunchTemplate, instanceTypes []*cloudprovider.InstanceType) []string {
	first := launchTemplate.InstanceTypes[0].Name
	candidates := []string{first}
	// With volumeSize expressions each type gets its own block device mappings, so the template of the first
	// type would not show what a policy does with the volumes of another one.
	if nodeClass.HasVolumeSizeExpressions() {
		return candidates
	}
	sameAMI := sets.New(lo.Map(amifamily.MapToInstanceTypes(instanceTypes, nodeClass.Status.AMIs)[launchTemplate.ImageID], func(it *cloudprovider.InstanceType, _ int) string {
		return it.Name
	})...)
	families := sets.New(instanceFamily(first))
	for _, it := range instanceTypes {
		if len(candidates) == maxRunInstancesDryRunTypes {
			break
		}
		if !sameAMI.Has(it.Name) || families.Has(instanceFamily(it.Name)) {
			continue
		}
		families.Insert(instanceFamily(it.Name))
		candidates = append(candidates, it.Name)
	}
	return candidates
}

func instanceFamily(instanceType string) string {
	family, _, _ := strings.Cut(instanceType, ".")
	return family
}

func (*Validation) requiredConditions() []string {
	return []string{
		v1.ConditionTypeAMIsReady,
		v1.ConditionTypeInstanceProfileReady,
		v1.ConditionTypeSecurityGroupsReady,
		v1.ConditionTypeSubnetsReady,
	}
}

func (*Validation) cacheKey(nodeClass *v1.EC2NodeClass, tags map[string]string) string {
	hash := lo.Must(hashstructure.Hash([]any{
		nodeClass.Status.Subnets,
		nodeClass.Status.SecurityGroups,
		nodeClass.Status.AMIs,
		nodeClass.Status.InstanceProfile,
		nodeClass.Spec,
		nodeClass.Annotations,
		tags,
		nodeClass.Spec.Kubelet.String(),
	}, hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true}))
	return fmt.Sprintf("%s:%016x", nodeClass.Name, hash)
}

// clearCacheEntries removes all cache entries associated with the given nodeclass from the validation cache
func (v *Validation) clearCacheEntries(nodeClass *v1.EC2NodeClass) {
	var toDelete []string
	for key := range v.cache.Items() {
		parts := strings.Split(key, ":")
		// NOTE: should never occur, indicates malformed cache key
		if len(parts) != 2 {
			continue
		}
		if parts[0] == nodeClass.Name {
			toDelete = append(toDelete, key)
		}
	}
	for _, key := range toDelete {
		v.cache.Delete(key)
	}
}

func getRunInstancesInput(
	tags map[string]string,
	launchTemplate *launchtemplate.LaunchTemplate,
	instanceType string,
	networkInterfaces []*amifamily.ResolvedNetworkInterface,
	subnet *v1.Subnet,
) *ec2.RunInstancesInput {
	return &ec2.RunInstancesInput{
		DryRun:   lo.ToPtr(true),
		MaxCount: lo.ToPtr[int32](1),
		MinCount: lo.ToPtr[int32](1),
		LaunchTemplate: &ec2types.LaunchTemplateSpecification{
			LaunchTemplateId: lo.ToPtr(launchTemplate.ID),
			Version:          lo.ToPtr(launchTemplate.Version),
		},
		InstanceType:      ec2types.InstanceType(instanceType),
		NetworkInterfaces: getNetworkInterfacesInput(networkInterfaces, subnet),
		TagSpecifications: []ec2types.TagSpecification{
			{
				ResourceType: ec2types.ResourceTypeInstance,
				Tags:         utils.EC2MergeTags(tags),
			},
			{
				ResourceType: ec2types.ResourceTypeVolume,
				Tags:         utils.EC2MergeTags(tags),
			},
			{
				ResourceType: ec2types.ResourceTypeNetworkInterface,
				Tags:         utils.EC2MergeTags(tags),
			},
		},
	}
}

func getFleetLaunchTemplateConfig(
	nodeClass *v1.EC2NodeClass,
	launchTemplate *launchtemplate.LaunchTemplate,
) []ec2types.FleetLaunchTemplateConfigRequest {
	var overrides []ec2types.FleetLaunchTemplateOverridesRequest
	for _, instanceType := range launchTemplate.InstanceTypes {
		for _, subnet := range nodeClass.Status.Subnets {
			overrides = append(overrides,
				ec2types.FleetLaunchTemplateOverridesRequest{
					InstanceType: ec2types.InstanceType(instanceType.Name),
					SubnetId:     lo.ToPtr(subnet.ID),
				},
			)
		}
	}
	return []ec2types.FleetLaunchTemplateConfigRequest{
		{
			LaunchTemplateSpecification: &ec2types.FleetLaunchTemplateSpecificationRequest{
				LaunchTemplateId: lo.ToPtr(launchTemplate.ID),
				Version:          lo.ToPtr(launchTemplate.Version),
			},
			Overrides: overrides,
		},
	}
}

// getPrioritizedInstanceTypes returns the set of instances which could be launched using this NodeClass based on the
// requirements of linked NodePools. If no NodePools exist for the given NodeClass, this function returns two default
// instance types (one x86_64 and one arm64). If the 2 default instance types are not compatible with the NodeClass,
// this function we'll use an instance type that could be selected with an open NodePool.
func (v *Validation) getPrioritizedInstanceTypes(ctx context.Context, nodeClass *v1.EC2NodeClass, nodePools []*karpv1.NodePool) ([]*cloudprovider.InstanceType, error) {
	// We should prioritize an InstanceType which will launch with a non-GPU (VariantStandard) AMI, since GPU
	// AMIs may have a larger snapshot size than that supported by the NodeClass' blockDeviceMappings.
	// Historical Issue: https://github.com/aws/karpenter-provider-aws/issues/7928
	instanceTypes, err := v.instanceTypeProvider.List(ctx, nodeClass)
	if err != nil {
		return nil, fmt.Errorf("listing instance types for nodeclass, %w", err)
	}
	instanceTypes = v.instanceTypeProvider.FilterForNodeClass(ctx, instanceTypes, nodeClass)
	compatibleInstanceTypes := getNodePoolCompatibleInstanceTypes(instanceTypes, nodePools)

	// If there weren't any matching instance types, we should fallback to some defaults. There's an instance type included
	// for both x86_64 and arm64 architectures, ensuring that there will be a matching AMI. We also fallback to the default
	// instance types if the AMI family is Windows. Karpenter currently incorrectly marks certain instance types as Windows
	// compatible, and dynamic instance type resolution may choose those instance types for the dry-run, even if they
	// wouldn't be chosen due to cost in practice. This ensures the behavior matches that on Karpenter v1.3, preventing a
	// potential regression for Windows users.
	// Tracking issue: https://github.com/aws/karpenter-provider-aws/issues/7985
	if len(compatibleInstanceTypes) == 0 || lo.ContainsBy([]string{
		v1.AMIFamilyWindows2019,
		v1.AMIFamilyWindows2022,
		v1.AMIFamilyWindows2025,
	}, func(family string) bool {
		return family == nodeClass.AMIFamily()
	}) {
		compatibleInstanceTypes = v.getFallbackInstanceTypes(instanceTypes)
	}
	// The dry-run uses the first instance type, so pick the cheapest on-demand one, like a real launch would.
	// Otherwise a policy that only allows some instance types (for example an SCP that denies large sizes) can
	// fail validation for the whole NodeClass with a type that would never be launched.
	return cloudprovider.InstanceTypes(getAMICompatibleInstanceTypes(compatibleInstanceTypes, nodeClass)).OrderByPrice(
		scheduling.NewRequirements(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, karpv1.CapacityTypeOnDemand)),
	), nil
}

func (v *Validation) getFallbackInstanceTypes(instanceTypes []*cloudprovider.InstanceType) []*cloudprovider.InstanceType {
	fallbackInstanceTypes := []*cloudprovider.InstanceType{
		{
			Name: string(ec2types.InstanceTypeM5Large),
			Requirements: scheduling.NewRequirements(append(
				lo.Values(amifamily.VariantStandard.Requirements()),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, karpv1.ArchitectureAmd64),
				// CEL expressions (e.g. volumeSize) are evaluated against these labels during the dry-run
				scheduling.NewRequirement(v1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "2"),
				scheduling.NewRequirement(v1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "8192"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpExists),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpExists),
			)...),
		},
		{
			Name: string(ec2types.InstanceTypeM6gLarge),
			Requirements: scheduling.NewRequirements(append(
				lo.Values(amifamily.VariantStandard.Requirements()),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, karpv1.ArchitectureArm64),
				// CEL expressions (e.g. volumeSize) are evaluated against these labels during the dry-run
				scheduling.NewRequirement(v1.LabelInstanceCPU, corev1.NodeSelectorOpIn, "2"),
				scheduling.NewRequirement(v1.LabelInstanceMemory, corev1.NodeSelectorOpIn, "8192"),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpExists),
				scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpExists),
			)...),
		},
	}
	fallbackInstanceTypes = lo.Filter(fallbackInstanceTypes, func(itFallback *cloudprovider.InstanceType, _ int) bool {
		it, ok := lo.Find(instanceTypes, func(it *cloudprovider.InstanceType) bool {
			return it.Name == itFallback.Name
		})
		if ok {
			// The synthetic type has no capacity of its own. Copy the real one so CEL variables derived from it
			// (e.g. max_pods) match what the scheduler sees, rather than evaluating as 0.
			itFallback.Capacity = it.Capacity
		}
		return ok
	})
	return lo.Ternary(len(fallbackInstanceTypes) == 0, instanceTypes, fallbackInstanceTypes)
}

func getTenancyType(nodePools []*karpv1.NodePool) ec2types.Tenancy {
	for _, np := range nodePools {
		reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(np.Spec.Template.Spec.Requirements...)
		if reqs.Has(v1.LabelInstanceTenancy) && reqs.Get(v1.LabelInstanceTenancy).Has(string(ec2types.TenancyDedicated)) {
			return ec2types.TenancyDedicated
		}
	}
	return ec2types.TenancyDefault
}

func getNodePoolCompatibleInstanceTypes(instanceTypes []*cloudprovider.InstanceType, nodePools []*karpv1.NodePool) []*cloudprovider.InstanceType {
	var compatibleInstanceTypes []*cloudprovider.InstanceType
	names := sets.New[string]()
	for _, np := range nodePools {
		reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(np.Spec.Template.Spec.Requirements...)
		if np.Spec.Template.Labels != nil {
			reqs.Add(lo.Values(scheduling.NewLabelRequirements(np.Spec.Template.Labels))...)
		}
		for _, it := range instanceTypes {
			if it.Requirements.Intersects(reqs) != nil {
				continue
			}
			if names.Has(it.Name) {
				continue
			}
			names.Insert(it.Name)
			compatibleInstanceTypes = append(compatibleInstanceTypes, it)
		}
	}
	return compatibleInstanceTypes
}

func getAMICompatibleInstanceTypes(instanceTypes []*cloudprovider.InstanceType, nodeClass *v1.EC2NodeClass) []*cloudprovider.InstanceType {
	amiMap := amifamily.MapToInstanceTypes(instanceTypes, nodeClass.Status.AMIs)
	var selectedInstanceTypes []*cloudprovider.InstanceType
	for _, ami := range nodeClass.Status.AMIs {
		if len(amiMap[ami.ID]) == 0 {
			continue
		}
		amiRequirements := scheduling.NewNodeSelectorRequirements(ami.Requirements...)
		if amiRequirements.IsCompatible(amifamily.VariantStandard.Requirements()) {
			selectedInstanceTypes = append(selectedInstanceTypes, amiMap[ami.ID]...)
		}
	}
	// If we fail to find an instance type compatible with a standard AMI, fallback
	if len(selectedInstanceTypes) == 0 && len(amiMap) != 0 {
		selectedInstanceTypes = lo.Flatten(lo.Values(amiMap))
	}

	return selectedInstanceTypes
}

// validateKubeletExpressions checks that all CEL expressions in the kubelet configuration compile successfully.
//
//nolint:gocyclo
func validateKubeletExpressions(celEnv *kubeletcel.CELEnvironment, kc *v1.ParsedKubeletConfig) error {
	// kc is the already-parsed kubelet config; a nil value (empty config or a parse error surfaced by
	// the structural ValidateKubeletConfig check upstream) means there's nothing left to validate.
	if kc == nil {
		return nil
	}
	if kc.MaxPods != nil && kc.MaxPods.Type == intstr.String {
		if err := celEnv.ValidateExpression(kc.MaxPods.StrVal); err != nil {
			return serrors.Wrap(
				fmt.Errorf("validating expression, %w", err),
				"field",
				"spec.kubelet.maxPods")
		}
	}
	for k, v := range kc.KubeReserved {
		if _, qErr := resource.ParseQuantity(v); qErr != nil {
			if err := celEnv.ValidateExpression(v); err != nil {
				return serrors.Wrap(
					fmt.Errorf("validating expression, %w", err),
					"field",
					fmt.Sprintf("spec.kubelet.kubeReserved[%s]", k))
			}
		}
	}
	for k, v := range kc.SystemReserved {
		if _, qErr := resource.ParseQuantity(v); qErr != nil {
			if err := celEnv.ValidateExpression(v); err != nil {
				return serrors.Wrap(
					fmt.Errorf("validating expression, %w", err),
					"field",
					fmt.Sprintf("spec.kubelet.systemReserved[%s]", k))
			}
		}
	}
	return nil
}

// validateBlockDeviceMappings rejects entries that no instance can launch with. Karpenter only maps EBS volumes, so an
// entry without ebs describes nothing to attach, and EC2 rejects a mapping without a device name for every AMI family.
//
// This is a status condition rather than a CRD rule so that it also covers EC2NodeClasses that are already stored, and
// clusters whose CRDs are upgraded separately from the controller.
func validateBlockDeviceMappings(blockDeviceMappings []*v1.BlockDeviceMapping) error {
	var messages []string
	for i, bdm := range blockDeviceMappings {
		if bdm == nil || lo.FromPtr(bdm.DeviceName) == "" {
			messages = append(messages, fmt.Sprintf("spec.blockDeviceMappings[%d].deviceName: must be set", i))
		}
		if bdm == nil || bdm.EBS == nil {
			messages = append(messages, fmt.Sprintf("spec.blockDeviceMappings[%d].ebs: must be set", i))
		}
	}
	if len(messages) == 0 {
		return nil
	}
	return errors.New(strings.Join(messages, "; "))
}

// validateKubeletFieldsSupported rejects kubelet config the NodeClass' AMI family won't fully apply.
// Only families that render the raw config through (AL2023) honor every valid kubelet field; the rest
// apply just the subset Karpenter maps to bootstrap, so any other field -- plus podsPerCore on families
// that have no setting for it (Bottlerocket) -- would be dropped silently, launching a node without the
// configuration the user set. Custom is exempt: it owns its userdata and ignores kubelet config entirely,
// so there's nothing for Karpenter to guarantee.
//
// A field can also be applied only in part rather than dropped outright, which needs its own check
// because the field is present in the config Karpenter maps and so looks supported.
func validateKubeletFieldsSupported(nodeClass *v1.EC2NodeClass, parsed *v1.ParsedKubeletConfig) error {
	if len(nodeClass.Spec.Kubelet) == 0 || nodeClass.AMIFamily() == v1.AMIFamilyCustom {
		return nil
	}
	flags := amifamily.GetAMIFamily(nodeClass.AMIFamily(), &amifamily.Options{}).FeatureFlags()
	if flags.SupportsArbitraryKubeletConfig {
		return nil
	}
	var messages []string
	unsupported := sets.New(v1.UnmanagedKubeletFields(nodeClass.Spec.Kubelet)...)
	// podsPerCore is a field Karpenter maps, but some families have no setting to render it into.
	if parsed != nil && parsed.PodsPerCore != nil && !flags.PodsPerCoreEnabled {
		unsupported.Insert("podsPerCore")
	}
	if unsupported.Len() > 0 {
		messages = append(messages, fmt.Sprintf("spec.kubelet has fields not applied by the %s AMI family that would be silently dropped: %s",
			nodeClass.AMIFamily(), strings.Join(sets.List(unsupported), ", ")))
	}
	if parsed != nil {
		messages = append(messages, validateClusterDNSSupported(nodeClass.AMIFamily(), parsed.ClusterDNS)...)
	}
	if len(messages) == 0 {
		return nil
	}
	return errors.New(strings.Join(messages, "; "))
}

// clusterDNSRegex matches the characters used by IP addresses, hostnames, and comma-separated lists of them. It's
// deliberately not an IP address check, since the AL2 bootstrap script splits the value on commas.
var clusterDNSRegex = regexp.MustCompile(`^[A-Za-z0-9.:,%_ -]*$`)

// validateClusterDNSSupported returns a message for each reason a family other than AL2023 or Custom can't apply clusterDNS.
func validateClusterDNSSupported(amiFamily string, clusterDNS []string) []string {
	var messages []string
	// These families pass clusterDNS to a single-valued bootstrap parameter (--dns-cluster-ip on AL2,
	// -DNSClusterIP on Windows, cluster-dns-ip on Bottlerocket), so only the first entry reaches the
	// kubelet and the rest are dropped. On AL2 the first entry also decides the node's --ip-family
	// (see bootstrap.EKS.isIPv6), so a mixed IPv4/IPv6 list would have whichever entry came first
	// silently choose for the whole node. Karpenter's own default is a single discovered kube-dns
	// address, so this can only trip on a list the user set.
	if len(clusterDNS) > 1 {
		messages = append(messages, fmt.Sprintf("spec.kubelet.clusterDNS: the %s AMI family doesn't accept multiple entries, only one, but %d were set",
			amiFamily, len(clusterDNS)))
	}
	// AL2 and Windows render clusterDNS into the bootstrap script, while Bottlerocket writes it as structured settings.
	if amiFamily != v1.AMIFamilyBottlerocket && !lo.EveryBy(clusterDNS, clusterDNSRegex.MatchString) {
		messages = append(messages, "spec.kubelet.clusterDNS: contains characters that aren't valid in an IP address or hostname")
	}
	return messages
}

func getNetworkInterfacesInput(ncNetworkInterfaces []*amifamily.ResolvedNetworkInterface, subnet *v1.Subnet) []ec2types.InstanceNetworkInterfaceSpecification {
	defaultInterface := []ec2types.InstanceNetworkInterfaceSpecification{
		{
			DeviceIndex: lo.ToPtr[int32](0),
			SubnetId:    lo.ToPtr(subnet.ID),
		},
	}
	networkInterfaces := lo.Ternary(ncNetworkInterfaces == nil,
		defaultInterface,
		lo.Map(ncNetworkInterfaces, func(networkInterface *amifamily.ResolvedNetworkInterface, _ int) ec2types.InstanceNetworkInterfaceSpecification {
			return ec2types.InstanceNetworkInterfaceSpecification{
				NetworkCardIndex: lo.ToPtr(networkInterface.NetworkCardIndex),
				DeviceIndex:      lo.ToPtr(networkInterface.DeviceIndex),
				InterfaceType:    lo.ToPtr(string(networkInterface.InterfaceType)),
				SubnetId:         lo.ToPtr(subnet.ID),
			}
		}))
	return networkInterfaces
}
