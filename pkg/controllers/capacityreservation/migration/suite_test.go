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

package migration_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/awslabs/operatorpkg/object"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/capacityreservation/capacitytype"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/capacityreservation/migration"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var stop context.CancelFunc
var env *coretest.Environment
var awsEnv *test.Environment
var cloudProvider *cloudprovider.CloudProvider
var recorder *coretest.EventRecorder
var capacityTypeController *capacitytype.Controller
var controller *migration.Controller
var nodeClass *v1.EC2NodeClass
var nodePool *karpv1.NodePool

const (
	zone         = "test-zone-1a"
	instanceType = "m5.large"
	platform     = "Linux/UNIX"
	ownerID      = "012345678901"
)

func TestMigration(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "Capacity Reservation Migration")
}

var _ = BeforeSuite(func() {
	env = coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithCRDs(v1alpha1.CRDs...), coretest.WithFieldIndexers(coretest.NodeProviderIDFieldIndexer(ctx)))
	ctx = gates(true, true)
	ctx, stop = context.WithCancel(ctx)
	awsEnv = test.NewEnvironment(ctx, env)
	cloudProvider = cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, events.NewRecorder(&record.FakeRecorder{}),
		env.Client, awsEnv.AMIProvider, awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.InstanceTypeStore, lo.ToPtr(""), awsEnv.RootVolumeProvider)
	recorder = coretest.NewEventRecorder()
})

var _ = AfterSuite(func() {
	stop()
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = BeforeEach(func() {
	awsEnv.Reset()
	recorder.Reset()
	migration.MigrationAttemptsTotal.Reset()
	migration.MigrationIneligible.Reset()
	migration.MigrationCoverageDurationSeconds.Reset()
	capacityTypeController = capacitytype.NewController(env.Client, cloudProvider)
	controller = migration.NewController(awsEnv.Clock, env.Client, awsEnv.InstanceProvider, awsEnv.CapacityReservationProvider, recorder)
	nodeClass = test.EC2NodeClass()
	nodePool = coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{
		Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn,
			Values: []string{karpv1.CapacityTypeReserved, karpv1.CapacityTypeOnDemand}}},
	}}}})
	ExpectApplied(ctx, env.Client, nodeClass, nodePool)
})

var _ = AfterEach(func() {
	ExpectCleanedUp(ctx, env.Client)
})

// gates returns ctx with the core ReservedCapacity and AWS ReservedCapacityMigration gates set.
func gates(reservedCapacity, migrationGate bool) context.Context {
	c := options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacityMigration: lo.ToPtr(migrationGate)}}))
	return coreoptions.ToContext(c, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(reservedCapacity)}}))
}

// reconcile runs one pass of every controller that writes reservation labels, as controllers.go registers them.
func reconcile(c context.Context) {
	GinkgoHelper()
	ExpectSingletonReconciled(c, capacityTypeController)
	if migration.Enabled(c) {
		ExpectSingletonReconciled(c, controller)
	}
}

func reservation(id string, available int32, mutate ...func(*ec2types.CapacityReservation)) ec2types.CapacityReservation {
	cr := ec2types.CapacityReservation{
		CapacityReservationId:  lo.ToPtr(id),
		AvailabilityZone:       lo.ToPtr(zone),
		InstanceType:           lo.ToPtr(instanceType),
		InstancePlatform:       ec2types.CapacityReservationInstancePlatform(platform),
		Tenancy:                ec2types.CapacityReservationTenancyDefault,
		OwnerId:                lo.ToPtr(ownerID),
		InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
		State:                  ec2types.CapacityReservationStateActive,
		ReservationType:        ec2types.CapacityReservationTypeDefault,
		AvailableInstanceCount: lo.ToPtr(available),
		TotalInstanceCount:     lo.ToPtr(available + 5),
	}
	for _, m := range mutate {
		m(&cr)
	}
	return cr
}

func endsIn(d time.Duration) func(*ec2types.CapacityReservation) {
	return func(cr *ec2types.CapacityReservation) { cr.EndDate = lo.ToPtr(time.Now().Add(d)) }
}

// setReservations seeds EC2 with crs and puts them into the EC2NodeClass status.
func setReservations(crs ...ec2types.CapacityReservation) {
	GinkgoHelper()
	awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{CapacityReservations: crs})
	awsEnv.CapacityReservationCache.Flush()
	nodeClass.Spec.CapacityReservationSelectorTerms = lo.Map(crs, func(cr ec2types.CapacityReservation, _ int) v1.CapacityReservationSelectorTerm {
		return v1.CapacityReservationSelectorTerm{ID: *cr.CapacityReservationId}
	})
	nodeClass.Status.CapacityReservations = lo.Map(crs, func(cr ec2types.CapacityReservation, _ int) v1.CapacityReservation {
		return v1.CapacityReservation{
			ID:                    *cr.CapacityReservationId,
			AvailabilityZone:      *cr.AvailabilityZone,
			InstanceType:          *cr.InstanceType,
			OwnerID:               *cr.OwnerId,
			InstanceMatchCriteria: string(cr.InstanceMatchCriteria),
			ReservationType:       lo.Ternary(cr.ReservationType == ec2types.CapacityReservationTypeCapacityBlock, v1.CapacityReservationTypeCapacityBlock, v1.CapacityReservationTypeDefault),
			Interruptible:         lo.FromPtr(cr.Interruptible),
			State:                 v1.CapacityReservationStateActive,
		}
	})
	ExpectApplied(ctx, env.Client, nodeClass)
}

type nodeOpts struct {
	instance  func(*ec2types.Instance)
	nodeClaim func(*karpv1.NodeClaim)
}

// targeted gives the instance preference capacity-reservations-only and target id, the shape Karpenter launches and migrates.
func targeted(id string, covered bool) nodeOpts {
	return withSpec(ec2types.CapacityReservationPreferenceCapacityReservationsOnly, id, lo.Ternary(covered, id, ""))
}

func withSpec(preference ec2types.CapacityReservationPreference, target, covering string) nodeOpts {
	return nodeOpts{instance: func(i *ec2types.Instance) {
		i.CapacityReservationSpecification = &ec2types.CapacityReservationSpecificationResponse{CapacityReservationPreference: preference}
		if target != "" {
			i.CapacityReservationSpecification.CapacityReservationTarget = &ec2types.CapacityReservationTargetResponse{CapacityReservationId: lo.ToPtr(target)}
		}
		if covering != "" {
			i.CapacityReservationId = lo.ToPtr(covering)
		}
	}}
}

func spot() nodeOpts {
	return nodeOpts{
		instance: func(i *ec2types.Instance) {
			i.SpotInstanceRequestId = lo.ToPtr("sir-1")
			i.InstanceLifecycle = ec2types.InstanceLifecycleTypeSpot
		},
		nodeClaim: func(nc *karpv1.NodeClaim) { nc.Labels[karpv1.CapacityTypeLabelKey] = karpv1.CapacityTypeSpot },
	}
}

// labeledReserved labels the NodeClaim, and so its Node, reserved in id.
func labeledReserved(id string) nodeOpts {
	return nodeOpts{nodeClaim: func(nc *karpv1.NodeClaim) {
		nc.Labels = lo.Assign(nc.Labels, map[string]string{
			karpv1.CapacityTypeLabelKey:              karpv1.CapacityTypeReserved,
			corecloudprovider.ReservationIDLabel:     id,
			v1.LabelCapacityReservationType:          string(v1.CapacityReservationTypeDefault),
			v1.LabelCapacityReservationInterruptible: "false",
		})
	}}
}

// makeNode creates an initialized on-demand NodeClaim, its Node, and the backing running instance.
func makeNode(opts ...nodeOpts) (*karpv1.NodeClaim, *corev1.Node, string) {
	GinkgoHelper()
	id := fake.InstanceID()
	inst := ec2types.Instance{
		InstanceId:      lo.ToPtr(id),
		ImageId:         lo.ToPtr(fake.ImageID()),
		InstanceType:    ec2types.InstanceType(instanceType),
		SubnetId:        lo.ToPtr(fake.SubnetID()),
		PlatformDetails: lo.ToPtr(platform),
		LaunchTime:      lo.ToPtr(time.Now()),
		State:           &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
		Placement:       &ec2types.Placement{AvailabilityZone: lo.ToPtr(zone), Tenancy: ec2types.TenancyDefault},
		CapacityReservationSpecification: &ec2types.CapacityReservationSpecificationResponse{
			CapacityReservationPreference: ec2types.CapacityReservationPreferenceNone,
		},
		Tags: []ec2types.Tag{
			{Key: lo.ToPtr(v1.NodePoolTagKey), Value: lo.ToPtr(nodePool.Name)},
			{Key: lo.ToPtr(v1.NodeClassTagKey), Value: lo.ToPtr(nodeClass.Name)},
			{Key: lo.ToPtr(v1.EKSClusterNameTagKey), Value: lo.ToPtr("test-cluster")},
		},
	}
	nc := coretest.NodeClaim(karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				karpv1.NodePoolLabelKey:        nodePool.Name,
				karpv1.CapacityTypeLabelKey:    karpv1.CapacityTypeOnDemand,
				corev1.LabelInstanceTypeStable: instanceType,
				corev1.LabelTopologyZone:       zone,
				karpv1.NodeRegisteredLabelKey:  "true",
			},
		},
		Spec: karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{Group: object.GVK(nodeClass).Group, Kind: object.GVK(nodeClass).Kind, Name: nodeClass.Name}},
		Status: karpv1.NodeClaimStatus{
			ProviderID: fmt.Sprintf("aws:///%s/%s", zone, id),
		},
	})
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeLaunched)
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeInitialized)
	for _, o := range opts {
		if o.instance != nil {
			o.instance(&inst)
		}
		if o.nodeClaim != nil {
			o.nodeClaim(nc)
		}
	}
	awsEnv.EC2API.Instances.Store(id, inst)
	node := coretest.NodeClaimLinkedNode(nc)
	node.Spec.Taints = lo.Reject(node.Spec.Taints, func(t corev1.Taint, _ int) bool { return t.MatchTaint(&karpv1.UnregisteredNoExecuteTaint) })
	ExpectApplied(ctx, env.Client, nc, node)
	return nc, node, id
}

func ec2Instance(id string) ec2types.Instance {
	GinkgoHelper()
	raw, ok := awsEnv.EC2API.Instances.Load(id)
	Expect(ok).To(BeTrue())
	return raw.(ec2types.Instance)
}

func setInstance(id string, mutate func(*ec2types.Instance)) {
	GinkgoHelper()
	inst := ec2Instance(id)
	mutate(&inst)
	awsEnv.EC2API.Instances.Store(id, inst)
}

func cover(id string) {
	GinkgoHelper()
	setInstance(id, func(i *ec2types.Instance) {
		i.CapacityReservationId = i.CapacityReservationSpecification.CapacityReservationTarget.CapacityReservationId
	})
}

// ec2Error is an EC2 error response as the SDK returns it.
func ec2Error(code string, status int) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
		Err:      &smithy.GenericAPIError{Code: code},
	}}
}

func coverageSeconds(c string) float64 {
	GinkgoHelper()
	m, ok := FindMetricWithLabelValues("karpenter_capacity_reservation_migration_coverage_duration_seconds", map[string]string{"case": c})
	Expect(ok).To(BeTrue())
	return m.GetHistogram().GetSampleSum()
}

// describeCalls counts DescribeCapacityReservations calls that asked for id.
func describeCalls(id string) int {
	n := 0
	awsEnv.EC2API.DescribeCapacityReservationsInputs.ForEach(func(in *ec2.DescribeCapacityReservationsInput) {
		if lo.Contains(in.CapacityReservationIds, id) {
			n++
		}
	})
	return n
}

func modifyCalls() int {
	return awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Calls()
}

func capacityLabels(nc *karpv1.NodeClaim, node *corev1.Node) []map[string]string {
	GinkgoHelper()
	pick := func(labels map[string]string) map[string]string {
		return lo.PickByKeys(labels, []string{karpv1.CapacityTypeLabelKey, corecloudprovider.ReservationIDLabel, v1.LabelCapacityReservationType, v1.LabelCapacityReservationInterruptible})
	}
	return []map[string]string{pick(ExpectExists(ctx, env.Client, nc).Labels), pick(ExpectExists(ctx, env.Client, node).Labels)}
}

func expectOnDemand(nc *karpv1.NodeClaim, node *corev1.Node) {
	GinkgoHelper()
	for _, labels := range capacityLabels(nc, node) {
		Expect(labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
		Expect(labels).ToNot(HaveKey(corecloudprovider.ReservationIDLabel))
	}
}

func expectReserved(nc *karpv1.NodeClaim, node *corev1.Node, id string) {
	GinkgoHelper()
	for _, labels := range capacityLabels(nc, node) {
		Expect(labels).To(Equal(map[string]string{
			karpv1.CapacityTypeLabelKey:              karpv1.CapacityTypeReserved,
			corecloudprovider.ReservationIDLabel:     id,
			v1.LabelCapacityReservationType:          string(v1.CapacityReservationTypeDefault),
			v1.LabelCapacityReservationInterruptible: "false",
		}))
	}
}

// migrationSeries lists the migration metrics that have any series.
func migrationSeries() []string {
	GinkgoHelper()
	return lo.Filter([]string{"attempts_total", "coverage_duration_seconds", "ineligible"}, func(name string, _ int) bool {
		_, found := FindMetricWithLabelValues("karpenter_capacity_reservation_migration_"+name, map[string]string{})
		return found
	})
}
