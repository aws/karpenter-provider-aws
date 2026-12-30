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

package instance_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	testv1alpha1 "sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/arczonalshift"
	arczonalshifttypes "github.com/aws/aws-sdk-go-v2/service/arczonalshift/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/object"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/apis/v1alpha1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/patrickmn/go-cache"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/efadra"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/providers/launchtemplate"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var env *coretest.Environment
var awsEnv *test.Environment
var cloudProvider *cloudprovider.CloudProvider

func TestAWS(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "InstanceProvider")
}

var _ = BeforeSuite(func() {
	env = coretest.NewEnvironment(coretest.WithCRDs(test.DisableCapacityReservationIDValidation(apis.CRDs)...), coretest.WithCRDs(testv1alpha1.CRDs...))
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true)}}))
	ctx = options.ToContext(ctx, test.Options())
	awsEnv = test.NewEnvironment(ctx, env)
	cloudProvider = cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, events.NewRecorder(&record.FakeRecorder{}),
		env.Client, awsEnv.AMIProvider, awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.InstanceTypeStore, lo.ToPtr(""), awsEnv.RootVolumeProvider)
})

var _ = AfterSuite(func() {
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = BeforeEach(func() {
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true)}}))
	ctx = options.ToContext(ctx, test.Options())
	awsEnv.Reset()
})

// counterValue returns the current value of a counter series, or 0 if the series
// doesn't exist yet. Used to assert deltas around an action, since the prometheus
// registry is process-global and accumulates across specs.
func counterValue(name string, labels map[string]string) float64 {
	metric, ok := FindMetricWithLabelValues(name, labels)
	if !ok {
		return 0
	}
	return metric.GetCounter().GetValue()
}

var _ = Describe("InstanceProvider", func() {
	var nodeClass *v1.EC2NodeClass
	var nodePool *karpv1.NodePool
	var nodeClaim *karpv1.NodeClaim
	BeforeEach(func() {
		nodeClass = test.EC2NodeClass()
		nodePool = coretest.NodePool(karpv1.NodePool{
			Spec: karpv1.NodePoolSpec{
				Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				},
			},
		})
		nodeClaim = coretest.NodeClaim(karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					karpv1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: karpv1.NodeClaimSpec{
				NodeClassRef: &karpv1.NodeClassReference{
					Group: object.GVK(nodeClass).Group,
					Kind:  object.GVK(nodeClass).Kind,
					Name:  nodeClass.Name,
				},
			},
		})
		_, err := awsEnv.SubnetProvider.List(ctx, nodeClass) // Hydrate the subnet cache
		Expect(err).To(BeNil())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
	})
	It("should return an ICE error when instance type truncation fails minValues validation", func() {
		// Set minValues on topology zone higher than available zones (3) so Truncate fails
		nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:       corev1.LabelTopologyZone,
				Operator:  corev1.NodeSelectorOpExists,
				MinValues: lo.ToPtr(50),
			},
		}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("truncating instance types"))
		Expect(instance).To(BeNil())
	})
	It("should return an ICE error when all attempted instance types return an ICE error", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		awsEnv.EC2API.InsufficientCapacityPools.Set([]fake.CapacityPool{
			{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "m5.xlarge", Zone: "test-zone-1a"},
			{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "m5.xlarge", Zone: "test-zone-1b"},
			{CapacityType: karpv1.CapacityTypeSpot, InstanceType: "m5.xlarge", Zone: "test-zone-1a"},
			{CapacityType: karpv1.CapacityTypeSpot, InstanceType: "m5.xlarge", Zone: "test-zone-1b"},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		// Filter down to a single instance type
		instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool { return i.Name == "m5.xlarge" })

		// Since all the capacity pools are ICEd. This should return back an ICE error
		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())
		// Validation cache should not be updated on failure
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))

		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())

		// Try creating again for on-demand
		instanceTypes, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		// Filter down to a single instance type
		instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool { return i.Name == "m5.xlarge" })

		instance, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())
		// Validation cache should not be updated on failure
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))

		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeTrue())
	})
	It("should mark an ICE'd additional on-demand class capacity type unavailable without marking on-demand", func() {
		const onDemandAlt = "on-demand-alt"
		Expect(corecloudprovider.SetCapacityTypeClassResolver(corecloudprovider.DefaultCapacityTypeClasses.With(corecloudprovider.CapacityTypeClasses{
			onDemandAlt: corecloudprovider.CapacityTypeClassOnDemand,
		}))).To(Succeed())
		DeferCleanup(coretest.ResetCapacityTypeClasses)
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
		nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{Key: karpv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{onDemandAlt}},
		}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())
		it, ok := lo.Find(instanceTypes, func(i *corecloudprovider.InstanceType) bool { return i.Name == "m5.xlarge" })
		Expect(ok).To(BeTrue())
		// No resolver in this suite adds offerings for the registered type, so give m5.xlarge one per on-demand offering
		zones := []string{"test-zone-1a", "test-zone-1b", "test-zone-1c"}
		altOfferings := lo.FilterMap(it.Offerings, func(o *corecloudprovider.Offering, _ int) (*corecloudprovider.Offering, bool) {
			if o.CapacityType() != karpv1.CapacityTypeOnDemand || !lo.Contains(zones, o.Zone()) {
				return nil, false
			}
			reqs := scheduling.NewRequirements(o.Requirements.Values()...)
			delete(reqs, karpv1.CapacityTypeLabelKey)
			reqs.Add(scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, onDemandAlt))
			return &corecloudprovider.Offering{Requirements: reqs, Price: o.Price, Available: true, Compatible: true}, true
		})
		Expect(lo.Uniq(lo.Map(altOfferings, func(o *corecloudprovider.Offering, _ int) string { return o.Zone() }))).To(ConsistOf(zones))
		alt := &corecloudprovider.InstanceType{Name: it.Name, Requirements: it.Requirements, Offerings: altOfferings, Capacity: it.Capacity, Overhead: it.Overhead}
		// The registered type launches as on-demand, so EC2 reports the ICE against on-demand pools
		awsEnv.EC2API.InsufficientCapacityPools.Set(lo.Map(zones, func(zone string, _ int) fake.CapacityPool {
			return fake.CapacityPool{CapacityType: karpv1.CapacityTypeOnDemand, InstanceType: "m5.xlarge", Zone: zone}
		}))

		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, []*corecloudprovider.InstanceType{alt})
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())
		for _, zone := range zones {
			subnets := test.GetSubnetsFromZone(zone, nodeClass.ZoneInfo())
			Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", zone, subnets, onDemandAlt)).To(BeTrue(), zone)
			Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", zone, subnets, karpv1.CapacityTypeOnDemand)).To(BeFalse(), zone)
		}
	})
	It("should return an ICE error when spot instances are used and SpotSLR can't be created", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("AuthFailure.ServiceLinkedRoleCreationNotPermitted"),
					ErrorMessage: lo.ToPtr("The provided credentials do not have permission to create the service-linked role for EC2 Spot Instances."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
				{
					ErrorCode:    lo.ToPtr("AuthFailure.ServiceLinkedRoleCreationNotPermitted"),
					ErrorMessage: lo.ToPtr("The provided credentials do not have permission to create the service-linked role for EC2 Spot Instances."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1b"),
						},
					},
				},
			},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		// Filter down to a single instance type
		instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool {
			return i.Name == "m5.xlarge"
		})

		// Since all the capacity pools are ICEd. This should return back an ICE error
		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())
		// Validation cache should not be updated on failure
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))

		// Capacity should get ICEd when this error is received
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.large", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.large", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.large", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.large", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())

		// Expect that an event is fired for Spot SLR not being created
		awsEnv.EventRecorder.DetectedEvent(`Attempted to launch a spot instance but failed due to "AuthFailure.ServiceLinkedRoleCreationNotPermitted"`)
	})
	DescribeTable("should not panic when CreateFleet errors are missing launch template overrides",
		func(output *ec2.CreateFleetOutput) {
			ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			awsEnv.EC2API.CreateFleetBehavior.Output.Set(output)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
			Expect(err).To(HaveOccurred())
			Expect(instance).To(BeNil())
		},
		Entry("nil LaunchTemplateAndOverrides", &ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{{
				ErrorCode:    lo.ToPtr("InternalError"),
				ErrorMessage: lo.ToPtr("An internal error has occurred"),
			}},
		}),
		Entry("nil Overrides", &ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{{
				ErrorCode:                  lo.ToPtr("InsufficientInstanceCapacity"),
				ErrorMessage:               lo.ToPtr("There is no Spot capacity available that matches your request."),
				LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{},
			}},
		}),
		Entry("an empty response", &ec2.CreateFleetOutput{}),
	)
	It("should still mark offerings unavailable and launch when one CreateFleet error is missing overrides", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			FleetId: lo.ToPtr("fleet-id"),
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("InternalError"),
					ErrorMessage: lo.ToPtr("An internal error has occurred"),
				},
				{
					ErrorCode:    lo.ToPtr("InsufficientInstanceCapacity"),
					ErrorMessage: lo.ToPtr("There is no Spot capacity available that matches your request."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
			},
			Instances: []ec2types.CreateFleetInstance{{
				InstanceIds:  []string{"i-0123456789abcdef0"},
				InstanceType: "m5.large",
				LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
					Overrides: &ec2types.FleetLaunchTemplateOverrides{
						InstanceType:     "m5.large",
						AvailabilityZone: lo.ToPtr("test-zone-1b"),
						SubnetId:         lo.ToPtr("subnet-test2"),
						ImageId:          lo.ToPtr("ami-123"),
					},
				},
			}},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).ToNot(HaveOccurred())
		Expect(instance.ID).To(Equal("i-0123456789abcdef0"))
		Expect(instance.Zone).To(Equal("test-zone-1b"))

		// The well-formed ICE error in the same response must still be recorded
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
	})
	It("should return an ICE error when max fleet count is reached", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("MaxFleetCountExceeded"),
					ErrorMessage: lo.ToPtr("You've reached your quota for maximum Fleet Requests for this account."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
			},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		// Filter down to a single instance type
		instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool {
			return i.Name == "m5.xlarge"
		})

		// Since all the capacity pools are ICEd. This should return back an ICE error
		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		fmt.Println(instance)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())

		// Capacity should get ICEd when this error is received
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeFalse())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())
	})
	It("should return an ICE error when the spot max price is too low", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("SpotMaxPriceTooLow"),
					ErrorMessage: lo.ToPtr("Your Spot request price of 0.001 is lower than the minimum required Spot request fulfillment price of 0.0406."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
			},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		// Filter down to a single instance type
		instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool {
			return i.Name == "m5.xlarge"
		})

		// Since all the capacity pools are ICEd. This should return back an ICE error
		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())

		// The spot offering should get ICEd when this error is received
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeTrue())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1b",
			test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), karpv1.CapacityTypeSpot)).To(BeFalse())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())
	})
	It("should return an ICE error but keep the reservation Available when it is out of capacity (ReservationCapacityExceeded)", func() {
		const targetReservationID = "cr-m5.large-1a-1"
		// Ensure that Karpenter believes a reservation is available, but the API returns no capacity when attempting to launch
		awsEnv.CapacityReservationProvider.SetAvailableInstanceCount(targetReservationID, 1)
		awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{
			CapacityReservations: []ec2types.CapacityReservation{
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1a"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr("012345678901"),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
					CapacityReservationId:  lo.ToPtr(targetReservationID),
					AvailableInstanceCount: lo.ToPtr[int32](0),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
				},
			},
		})
		nodeClass.Status.CapacityReservations = append(nodeClass.Status.CapacityReservations, v1.CapacityReservation{
			ID:                    "cr-m5.large-1a-1",
			AvailabilityZone:      "test-zone-1a",
			InstanceMatchCriteria: string(ec2types.InstanceMatchCriteriaTargeted),
			InstanceType:          "m5.large",
			OwnerID:               "012345678901",
			State:                 v1.CapacityReservationStateActive,
			ReservationType:       v1.CapacityReservationTypeDefault,
		})
		nodeClaim.Spec.Requirements = append(
			nodeClaim.Spec.Requirements,
			karpv1.NodeSelectorRequirementWithMinValues{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{karpv1.CapacityTypeReserved},
			},
		)
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)

		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())
		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())
		// Validation cache should not be updated on failure
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))

		// ReservationCapacityExceeded means the reservation is out of capacity, not unhealthy. Capacity and health are
		// independent axes, so the offering must stay Available (it is not marked in the UnavailableOfferings cache) —
		// its zero remaining capacity is tracked by the reservation manager. The launch still ICEs because a full
		// reservation isn't launchable, but the offering must remain a valid target for when a slot frees up.
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.large", "test-zone-1a", nil, karpv1.CapacityTypeReserved)).To(BeFalse())
	})
	It("should not mark capacity reservations unavailable for RequestLimitExceeded CreateFleet errors", func() {
		const targetReservationID = "cr-m5.large-1a-1"

		// Ensure Karpenter believes a reservation is available
		awsEnv.CapacityReservationProvider.SetAvailableInstanceCount(targetReservationID, 1)

		// Make DescribeCapacityReservations show it as available too
		awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{
			CapacityReservations: []ec2types.CapacityReservation{
				{
					AvailabilityZone:       lo.ToPtr("test-zone-1a"),
					InstanceType:           lo.ToPtr("m5.large"),
					OwnerId:                lo.ToPtr("012345678901"),
					InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
					CapacityReservationId:  lo.ToPtr(targetReservationID),
					AvailableInstanceCount: lo.ToPtr[int32](1),
					State:                  ec2types.CapacityReservationStateActive,
					ReservationType:        ec2types.CapacityReservationTypeDefault,
				},
			},
		})

		// Make the NodeClass believe it has a matching reservation
		nodeClass.Status.CapacityReservations = append(nodeClass.Status.CapacityReservations, v1.CapacityReservation{
			ID:                    targetReservationID,
			AvailabilityZone:      "test-zone-1a",
			InstanceMatchCriteria: string(ec2types.InstanceMatchCriteriaTargeted),
			InstanceType:          "m5.large",
			OwnerID:               "012345678901",
			State:                 v1.CapacityReservationStateActive,
			ReservationType:       v1.CapacityReservationTypeDefault,
		})

		// Force reserved capacity launch
		nodeClaim.Spec.Requirements = append(
			nodeClaim.Spec.Requirements,
			karpv1.NodeSelectorRequirementWithMinValues{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{karpv1.CapacityTypeReserved},
			},
		)

		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)

		// CreateFleet returns throttling errors and launches nothing
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Instances: []ec2types.CreateFleetInstance{},
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("RequestLimitExceeded"),
					ErrorMessage: lo.ToPtr("Request limit exceeded."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.large",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
			},
		})

		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		// Keep it deterministic
		instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool { return i.Name == "m5.large" })

		created, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(HaveOccurred())
		Expect(created).To(BeNil())

		// Throttling should not mark the reservation unavailable
		Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount(targetReservationID)).To(Equal(1))
	})
	It("should emit a zone-dimensioned launch failure metric for each CreateFleet offering error", func() {
		// Pin to on-demand so the emitted capacity_type dimension is deterministic.
		nodeClaim.Spec.Requirements = append(nodeClaim.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
			Key:      karpv1.CapacityTypeLabelKey,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{karpv1.CapacityTypeOnDemand},
		})
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)

		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Instances: []ec2types.CreateFleetInstance{},
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("RequestLimitExceeded"),
					ErrorMessage: lo.ToPtr("Request limit exceeded."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.large",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
				{
					ErrorCode:    lo.ToPtr("RequestLimitExceeded"),
					ErrorMessage: lo.ToPtr("Request limit exceeded."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.2xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
			},
		})

		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		// reason is the canonical classification from awserrors.ToReasonMessage.
		labels := map[string]string{
			"zone":          "test-zone-1a",
			"zone_id":       "tstz1-1a",
			"capacity_type": karpv1.CapacityTypeOnDemand,
			"reason":        "RequestLimitExceeded",
		}
		before := counterValue("karpenter_cloudprovider_instance_launch_failures_total", labels)

		_, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(HaveOccurred())

		// zone_id is resolved from the NodeClass subnets, since CreateFleet errors don't echo it.
		after := counterValue("karpenter_cloudprovider_instance_launch_failures_total", labels)
		Expect(after - before).To(Equal(float64(2)))
	})
	It("should record the generic launch failure reason and an empty zone_id for an unrecognized error in an unknown zone", func() {
		nodeClaim.Spec.Requirements = append(nodeClaim.Spec.Requirements, karpv1.NodeSelectorRequirementWithMinValues{
			Key:      karpv1.CapacityTypeLabelKey,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{karpv1.CapacityTypeOnDemand},
		})
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)

		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Instances: []ec2types.CreateFleetInstance{},
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("SomeBrandNewEC2ErrorCode"),
					ErrorMessage: lo.ToPtr("unexpected."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.large",
							AvailabilityZone: lo.ToPtr("unknown-zone-9z"),
						},
					},
				},
			},
		})

		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		// An unrecognized code falls through to the generic "LaunchFailed" reason, and the
		// zone is unresolvable (no matching NodeClass subnet) so zone_id is empty.
		labels := map[string]string{
			"zone":          "unknown-zone-9z",
			"zone_id":       "",
			"capacity_type": karpv1.CapacityTypeOnDemand,
			"reason":        "LaunchFailed",
		}
		before := counterValue("karpenter_cloudprovider_instance_launch_failures_total", labels)

		_, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(HaveOccurred())

		after := counterValue("karpenter_cloudprovider_instance_launch_failures_total", labels)
		Expect(after - before).To(Equal(float64(1)))
	})
	It("should return a VolumeTypeNotAvailableInZone create error without marking offerings unavailable", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Instances: []ec2types.CreateFleetInstance{},
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("VolumeTypeNotAvailableInZone"),
					ErrorMessage: lo.ToPtr("Instance launch can not be fulfilled as 'gp3a' volumes are not supported in this zone."),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
			},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		_, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeFalse())
		createErr := &corecloudprovider.CreateError{}
		Expect(errors.As(err, &createErr)).To(BeTrue())
		Expect(createErr.ConditionReason).To(Equal("VolumeTypeNotAvailableInZone"))
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a",
			test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), karpv1.CapacityTypeOnDemand)).To(BeFalse())
	})
	It("should treat instances which launched into open ODCRs as on-demand when the ReservedCapacity gate is disabled", func() {
		id := fake.InstanceID()
		awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
			Reservations: []ec2types.Reservation{{
				Instances: []ec2types.Instance{{
					State:                 &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
					PrivateDnsName:        lo.ToPtr(fake.PrivateDNSName()),
					Placement:             &ec2types.Placement{AvailabilityZone: lo.ToPtr(fake.DefaultRegion)},
					LaunchTime:            lo.ToPtr(time.Now().Add(-time.Minute)),
					InstanceId:            &id,
					InstanceType:          "m5.large",
					CapacityReservationId: lo.ToPtr("cr-foo"),
				}},
			}},
		})

		coreoptions.FromContext(ctx).FeatureGates.ReservedCapacity = false
		nodeClaims, err := cloudProvider.List(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(nodeClaims).To(HaveLen(1))
		Expect(nodeClaims[0].Status.ProviderID).To(ContainSubstring(id))
		Expect(nodeClaims[0].Labels).To(HaveKeyWithValue(karpv1.CapacityTypeLabelKey, karpv1.CapacityTypeOnDemand))
		Expect(nodeClaims[0].Labels).ToNot(HaveKey(v1.LabelCapacityReservationID))
	})
	It("should return all NodePool-owned instances from List", func() {
		ids := sets.New[string]()
		// Provision instances that have the karpenter.sh/nodepool key
		for range 20 {
			instanceID := fake.InstanceID()
			awsEnv.EC2API.Instances.Store(
				instanceID,
				ec2types.Instance{
					State: &ec2types.InstanceState{
						Name: ec2types.InstanceStateNameRunning,
					},
					Tags: []ec2types.Tag{
						{
							Key:   aws.String(fmt.Sprintf("kubernetes.io/cluster/%s", options.FromContext(ctx).ClusterName)),
							Value: aws.String("owned"),
						},
						{
							Key:   aws.String(karpv1.NodePoolLabelKey),
							Value: aws.String("default"),
						},
						{
							Key:   aws.String(v1.LabelNodeClass),
							Value: aws.String("default"),
						},
						{
							Key:   aws.String(v1.EKSClusterNameTagKey),
							Value: aws.String(options.FromContext(ctx).ClusterName),
						},
					},
					PrivateDnsName: aws.String(fake.PrivateDNSName()),
					Placement: &ec2types.Placement{
						AvailabilityZone: aws.String(fake.DefaultRegion),
					},
					// Launch time was 1m ago
					LaunchTime:   aws.Time(time.Now().Add(-time.Minute)),
					InstanceId:   lo.ToPtr(instanceID),
					InstanceType: "m5.large",
				},
			)
			ids.Insert(instanceID)
		}
		// Provision instances that do not have this tag key
		for i := 0; i < 20; i++ {
			instanceID := fake.InstanceID()
			awsEnv.EC2API.Instances.Store(
				instanceID,
				ec2types.Instance{
					State: &ec2types.InstanceState{
						Name: ec2types.InstanceStateNameRunning,
					},
					PrivateDnsName: aws.String(fake.PrivateDNSName()),
					Placement: &ec2types.Placement{
						AvailabilityZone: aws.String(fake.DefaultRegion),
					},
					// Launch time was 1m ago
					LaunchTime:   aws.Time(time.Now().Add(-time.Minute)),
					InstanceId:   lo.ToPtr(instanceID),
					InstanceType: "m5.large",
				},
			)
		}
		instances, err := awsEnv.InstanceProvider.List(ctx)
		Expect(err).To(BeNil())
		Expect(instances).To(HaveLen(20))

		retrievedIDs := sets.New(lo.Map(instances, func(i *instance.Instance, _ int) string { return i.ID })...)
		Expect(ids.Equal(retrievedIDs)).To(BeTrue())
	})
	DescribeTable("should handle subnet IP exhaustion correctly",
		func(zoneInfo []v1.ZoneInfo, subnetsToMarkUnavailable []string, expectedZoneAvailability map[string]bool) {
			nodeClass.Status.Subnets = lo.Flatten(lo.Map(zoneInfo, func(zi v1.ZoneInfo, _ int) []v1.Subnet {
				return lo.Map(zi.SubnetIDs, func(subnetID string, _ int) v1.Subnet {
					return v1.Subnet{
						ID:     subnetID,
						Zone:   zi.Zone,
						ZoneID: zi.ZoneID,
					}
				})
			}))
			ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)

			awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
				Errors: lo.Map(subnetsToMarkUnavailable, func(subnetID string, _ int) ec2types.CreateFleetError {
					zone, _ := lo.Find(zoneInfo, func(zi v1.ZoneInfo) bool {
						return lo.Contains(zi.SubnetIDs, subnetID)
					})
					return ec2types.CreateFleetError{
						ErrorCode:    lo.ToPtr("InsufficientFreeAddressesInSubnet"),
						ErrorMessage: lo.ToPtr("There are insufficient free addresses in that subnet to run instance"),
						LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
							Overrides: &ec2types.FleetLaunchTemplateOverrides{
								InstanceType:     "m5.xlarge",
								AvailabilityZone: lo.ToPtr(zone.Zone),
								SubnetId:         lo.ToPtr(subnetID),
							},
						},
					}
				}),
			})
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			// We expect to treat that error as an ICE
			instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
			Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
			Expect(instance).To(BeNil())

			// Verify zone availability expectations
			for zone, shouldBeUnavailable := range expectedZoneAvailability {
				for _, it := range instanceTypes {
					Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable(
						ec2types.InstanceType(it.Name),
						zone,
						test.GetSubnetsFromZone(zone, nodeClass.ZoneInfo()),
						"on-demand",
					)).To(Equal(shouldBeUnavailable))
				}
			}
		},
		Entry("zone unavailable when 1 subnet gets ICEd with 1 subnet in zone",
			[]v1.ZoneInfo{
				{Zone: "test-zone-1a", ZoneID: "use1-az1", SubnetIDs: []string{"subnet-1a-1"}},
				{Zone: "test-zone-1b", ZoneID: "use1-az2", SubnetIDs: []string{"subnet-1b-1"}},
				{Zone: "test-zone-1c", ZoneID: "use1-az3", SubnetIDs: []string{"subnet-1c-1"}},
			},
			[]string{"subnet-1a-1"},
			map[string]bool{
				"test-zone-1a": true,
				"test-zone-1b": false,
				"test-zone-1c": false,
			},
		),
		Entry("zone available when only 1 subnet gets ICEd with multiple subnets in zone",
			[]v1.ZoneInfo{
				{Zone: "test-zone-1a", ZoneID: "use1-az1", SubnetIDs: []string{"subnet-1a-1", "subnet-1a-2", "subnet-1a-3"}},
				{Zone: "test-zone-1b", ZoneID: "use1-az2", SubnetIDs: []string{"subnet-1b-1"}},
				{Zone: "test-zone-1c", ZoneID: "use1-az3", SubnetIDs: []string{"subnet-1c-1"}},
			},
			[]string{"subnet-1a-1"},
			map[string]bool{
				"test-zone-1a": false,
				"test-zone-1b": false,
				"test-zone-1c": false,
			},
		),
		Entry("zone unavailable when all subnets in zone get ICEd",
			[]v1.ZoneInfo{
				{Zone: "test-zone-1a", ZoneID: "use1-az1", SubnetIDs: []string{"subnet-1a-1", "subnet-1a-2", "subnet-1a-3"}},
				{Zone: "test-zone-1b", ZoneID: "use1-az2", SubnetIDs: []string{"subnet-1b-1"}},
				{Zone: "test-zone-1c", ZoneID: "use1-az3", SubnetIDs: []string{"subnet-1c-1"}},
			},
			[]string{"subnet-1a-1", "subnet-1a-2", "subnet-1a-3"},
			map[string]bool{
				"test-zone-1a": true,
				"test-zone-1b": false,
				"test-zone-1c": false,
			},
		),
	)
	DescribeTable("should treat a subnet without room for the requested secondary addresses or prefixes as out of IPs", func(message string) {
		nodeClass.Status.Subnets = []v1.Subnet{
			{ID: "subnet-1a-1", Zone: "test-zone-1a", ZoneID: "use1-az1"},
			{ID: "subnet-1b-1", Zone: "test-zone-1b", ZoneID: "use1-az2"},
		}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("InvalidParameterValue"),
					ErrorMessage: lo.ToPtr(message),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
							SubnetId:         lo.ToPtr("subnet-1a-1"),
						},
					},
				},
			},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())
		for _, it := range instanceTypes {
			Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable(ec2types.InstanceType(it.Name), "test-zone-1a", test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), "on-demand")).To(BeTrue())
			Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable(ec2types.InstanceType(it.Name), "test-zone-1b", test.GetSubnetsFromZone("test-zone-1b", nodeClass.ZoneInfo()), "on-demand")).To(BeFalse())
		}
	},
		Entry("secondary IPs", "Not enough free addresses in subnet subnet-1a-1"),
		Entry("prefixes", "There aren't sufficient free Ipv4 addresses or prefixes"),
	)
	It("should not treat other InvalidParameterValue errors as out of IPs", func() {
		nodeClass.Status.Subnets = []v1.Subnet{{ID: "subnet-1a-1", Zone: "test-zone-1a", ZoneID: "use1-az1"}}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("InvalidParameterValue"),
					ErrorMessage: lo.ToPtr("Value (eks-test) for parameter iamInstanceProfile.name is invalid"),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
							SubnetId:         lo.ToPtr("subnet-1a-1"),
						},
					},
				},
			},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		_, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeFalse())
		Expect(awsEnv.UnavailableOfferingsCache.IsUnavailable("m5.xlarge", "test-zone-1a", test.GetSubnetsFromZone("test-zone-1a", nodeClass.ZoneInfo()), "on-demand")).To(BeFalse())
	})
	It("should deprioritize subnets on subsequent launches after subnet IP exhaustion", func() {
		awsEnv.EC2API.DescribeSubnetsBehavior.Output.Set(&ec2.DescribeSubnetsOutput{
			Subnets: []ec2types.Subnet{
				{
					SubnetId:                aws.String("subnet-1a-1"),
					AvailabilityZone:        aws.String("test-zone-1a"),
					AvailabilityZoneId:      aws.String("use1-az1"),
					AvailableIpAddressCount: aws.Int32(50),
					VpcId:                   aws.String("vpc-test1"),
				},
				{
					SubnetId:                aws.String("subnet-1a-2"),
					AvailabilityZone:        aws.String("test-zone-1a"),
					AvailabilityZoneId:      aws.String("use1-az1"),
					AvailableIpAddressCount: aws.Int32(200), // more IPs - should be preferred
					VpcId:                   aws.String("vpc-test1"),
				},
			},
		})
		nodeClass.Status.Subnets = []v1.Subnet{
			{ID: "subnet-1a-1", Zone: "test-zone-1a", ZoneID: "use1-az1"},
			{ID: "subnet-1a-2", Zone: "test-zone-1a", ZoneID: "use1-az1"},
		}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		_, err := awsEnv.SubnetProvider.List(ctx, nodeClass)
		Expect(err).To(BeNil())

		// ICE subnet-1a-2 on first launch attempt
		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Errors: []ec2types.CreateFleetError{
				{
					ErrorCode:    lo.ToPtr("InsufficientFreeAddressesInSubnet"),
					ErrorMessage: lo.ToPtr("There are insufficient free addresses in that subnet to run instance"),
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							InstanceType:     "m5.xlarge",
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
							SubnetId:         lo.ToPtr("subnet-1a-2"),
						},
					},
				},
			},
		})
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())
		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
		Expect(instance).To(BeNil())
		// Validation cache should not be updated on failure
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))

		// Verify that subnet-1a-2 is the chosen subnet as it has the most IPs
		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
		cfCall := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
		Expect(cfCall.LaunchTemplateConfigs).To(HaveLen(1))
		Expect(cfCall.LaunchTemplateConfigs[0].Overrides).To(HaveLen(1))
		Expect(lo.FromPtr(cfCall.LaunchTemplateConfigs[0].Overrides[0].SubnetId)).To(Equal("subnet-1a-2"))

		awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
			Instances: []ec2types.CreateFleetInstance{
				{
					InstanceIds:  []string{fake.InstanceID()},
					InstanceType: "m5.xlarge",
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							SubnetId:         lo.ToPtr("subnet-1a-1"),
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				},
			},
		})
		instance, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(BeNil())
		Expect(instance).ToNot(BeNil())

		// Verify that subnet-1a-1 is the chosen subnet as it now has the most IPs
		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
		cfCall = awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
		Expect(cfCall.LaunchTemplateConfigs).To(HaveLen(1))
		Expect(cfCall.LaunchTemplateConfigs[0].Overrides).To(HaveLen(1))
		Expect(lo.FromPtr(cfCall.LaunchTemplateConfigs[0].Overrides[0].SubnetId)).To(Equal("subnet-1a-1"))
	})
	It("should update validation cache when CreateFleet succeeds and launches instances", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))

		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).ToNot(HaveOccurred())
		Expect(instance).ToNot(BeNil())
		// Validation cache should be updated on success
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(1))
	})
	It("should not update validation cache when CreateFleet fails", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))

		awsEnv.EC2API.CreateFleetBehavior.Error.Set(&smithy.GenericAPIError{
			Code: "UnauthorizedOperation",
		})

		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		instance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(HaveOccurred())
		Expect(instance).To(BeNil())
		// Validation cache should not be updated on failure
		Expect(awsEnv.ValidationCache.Items()).To(HaveLen(0))
	})
	It("should use priotiztied allocation stragaty for an on-demand nodeclaim using nodeoverlay pricing", func() {
		nodeClaim.Annotations = map[string]string{v1alpha1.PriceOverlayAppliedAnnotationKey: "true"}
		nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values: []string{
					"on-demand",
				},
			},
		}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		_, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(BeNil())

		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(BeNumerically("==", 1))
		priotiztied := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()

		Expect(priotiztied.OnDemandOptions.AllocationStrategy).To(Equal(ec2types.FleetOnDemandAllocationStrategyPrioritized))
	})
	It("should use lowest price allocation stragaty by default for on-demand nodeclaims", func() {
		nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values: []string{
					"on-demand",
				},
			},
		}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		_, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(BeNil())

		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(BeNumerically("==", 1))
		priotiztied := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()

		Expect(priotiztied.OnDemandOptions.AllocationStrategy).To(Equal(ec2types.FleetOnDemandAllocationStrategyLowestPrice))
	})
	It("should use capacity optimized prioritized allocation stragaty for an spot nodeclaim using nodeoverlay", func() {
		nodeClaim.Annotations = map[string]string{v1alpha1.PriceOverlayAppliedAnnotationKey: "true"}
		nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values: []string{
					"spot",
				},
			},
		}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		_, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(BeNil())

		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(BeNumerically("==", 1))
		priotiztied := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()

		Expect(priotiztied.SpotOptions.AllocationStrategy).To(Equal(ec2types.SpotAllocationStrategyCapacityOptimizedPrioritized))
	})
	It("should use price capacity optimized allocation stragaty by default for spot nodeclaims", func() {
		nodeClaim.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				Key:      karpv1.CapacityTypeLabelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values: []string{
					"spot",
				},
			},
		}
		ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())

		_, err = awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
		Expect(err).To(BeNil())

		Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(BeNumerically("==", 1))
		priotiztied := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()

		Expect(priotiztied.SpotOptions.AllocationStrategy).To(Equal(ec2types.SpotAllocationStrategyPriceCapacityOptimized))
	})
	Context("EFA Count", func() {
		DescribeTable("should set EFACount based on NodeClass NetworkInterfaces configuration",
			func(networkInterfaces []*v1.NetworkInterface, numEFAs int) {
				nodeClass.Spec.NetworkInterfaces = networkInterfaces
				ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
				Expect(err).ToNot(HaveOccurred())

				instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool {
					return i.Name == "g4dn.8xlarge"
				})

				createdInstance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
				Expect(err).To(BeNil())
				Expect(createdInstance).ToNot(BeNil())
				Expect(createdInstance.EFACount).To(Equal(numEFAs))
			},
			Entry("with 1 EFA device", []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: 0,
					DeviceIndex:      1,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
			}, 1),
			Entry("with no EFA device", []*v1.NetworkInterface{{
				NetworkCardIndex: 0,
				DeviceIndex:      0,
				InterfaceType:    v1.InterfaceTypeInterface,
			},
			}, 0),
		)
		It("should set EFACount based on instance type capacity when NodeClaim was allocated dra.net devices", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{
				karpv1.DRADriversAnnotationKey: efadra.DriverName,
			})
			ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool {
				return i.Name == "g4dn.8xlarge"
			})

			createdInstance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
			Expect(err).To(BeNil())
			Expect(createdInstance).ToNot(BeNil())
			Expect(createdInstance.EFACount).To(Equal(1))
		})
		It("should set EFACount based on instance type capacity when NodeClaim requests EFA", func() {
			// NodeClaim requests EFA resource
			nodeClaim.Spec.Resources.Requests = corev1.ResourceList{
				v1.ResourceEFA: resource.MustParse(fmt.Sprint(1)),
			}
			ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool {
				return i.Name == "g4dn.8xlarge"
			})

			createdInstance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
			Expect(err).To(BeNil())
			Expect(createdInstance).ToNot(BeNil())
			Expect(createdInstance.EFACount).To(Equal(1))
		})
		It("should set EFACount to 0 when no EFA is configured", func() {
			ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			createdInstance, err := awsEnv.InstanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
			Expect(err).To(BeNil())
			Expect(createdInstance).ToNot(BeNil())
			Expect(createdInstance.EFACount).To(Equal(0))
		})
		DescribeTable("should decide EFA with the efa.Provider passed with WithEFAProvider",
			func(enabled bool, requestEFA bool, expected int) {
				if requestEFA {
					nodeClaim.Spec.Resources.Requests = corev1.ResourceList{v1.ResourceEFA: resource.MustParse("1")}
				}
				ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
				Expect(err).ToNot(HaveOccurred())
				instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool {
					return i.Name == "g4dn.8xlarge"
				})

				provider := instance.NewDefaultProvider(
					ctx,
					"",
					awsEnv.EventRecorder,
					awsEnv.EC2API,
					awsEnv.UnavailableOfferingsCache,
					awsEnv.SubnetProvider,
					awsEnv.LaunchTemplateProvider,
					awsEnv.CapacityReservationProvider,
					awsEnv.PlacementGroupProvider,
					awsEnv.ZonalShiftProvider,
					awsEnv.InstanceCache,
					awsEnv.ValidationCache,
					instance.WithEFAProvider(staticEFAProvider(enabled)),
				)
				createdInstance, err := provider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
				Expect(err).To(BeNil())
				Expect(createdInstance.EFACount).To(Equal(expected))
			},
			// When enabled, every EFA interface the instance type supports is attached, whatever the request.
			Entry("enabled without an EFA request", true, false, 1),
			Entry("disabled despite an EFA request", false, true, 0),
		)
	})
	Context("Zonal Shift", func() {
		var instanceID string
		BeforeEach(func() {
			// Store an instance in the shifted zone and populate the cache
			ec2Instance := test.EC2Instance(ec2types.Instance{
				Placement: &ec2types.Placement{
					AvailabilityZone:   aws.String("test-zone-1a"),
					AvailabilityZoneId: aws.String("tstz1-1a"),
				},
			})
			instanceID = aws.ToString(ec2Instance.InstanceId)
			awsEnv.EC2API.Instances.Store(instanceID, ec2Instance)

			_, err := awsEnv.InstanceProvider.Get(ctx, instanceID)
			Expect(err).ToNot(HaveOccurred())
			awsEnv.EC2API.DescribeInstancesBehavior.CalledWithInput.Reset()
			awsEnv.EC2API.TerminateInstancesBehavior.CalledWithInput.Reset()
			awsEnv.EC2API.CreateTagsBehavior.CalledWithInput.Reset()

			// Activate a zonal shift for tstz1-1a
			awsEnv.ARCZonalShiftAPI.GetManagedResourceBehavior.Output.Set(&arczonalshift.GetManagedResourceOutput{
				ZonalShifts: []arczonalshifttypes.ZonalShiftInResource{
					{
						AwayFrom:      aws.String("tstz1-1a"),
						ExpiryTime:    aws.Time(time.Now().Add(time.Hour)),
						AppliedStatus: arczonalshifttypes.AppliedStatusApplied,
					},
				},
			})
			Expect(awsEnv.ZonalShiftProvider.UpdateZonalShifts(ctx)).To(Succeed())
		})
		It("should not call DescribeInstances for instances in a zonally shifted AZ", func() {
			inst, err := awsEnv.InstanceProvider.Get(ctx, instanceID, instance.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			Expect(inst.ID).To(Equal(instanceID))
			Expect(inst.ZoneID).To(Equal("tstz1-1a"))
			Expect(awsEnv.EC2API.DescribeInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should not call TerminateInstances for instances in a zonally shifted AZ", func() {
			// Assert a delta around the action: the intentional zonal-shift skip must NOT be
			// counted as a termination failure, regardless of any series other specs created.
			labels := map[string]string{"zone": "test-zone-1a", "zone_id": "tstz1-1a"}
			before := counterValue("karpenter_cloudprovider_instance_termination_failures_total", labels)

			err := awsEnv.InstanceProvider.Delete(ctx, instanceID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("zonally shifted"))
			Expect(awsEnv.EC2API.DescribeInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			Expect(awsEnv.EC2API.TerminateInstancesBehavior.CalledWithInput.Len()).To(Equal(0))

			after := counterValue("karpenter_cloudprovider_instance_termination_failures_total", labels)
			Expect(after - before).To(Equal(float64(0)))
		})
		It("should not call ModifyInstanceCapacityReservationAttributes for instances in a zonally shifted AZ", func() {
			err := awsEnv.InstanceProvider.ModifyCapacityReservationTarget(ctx, instanceID, "cr-1")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("zonally shifted"))
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.Calls()).To(Equal(0))
		})
		It("should not call RebootInstances for instances in a zonally shifted AZ", func() {
			err := awsEnv.InstanceProvider.Reboot(ctx, instanceID, "op-1")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("zonally shifted"))
			Expect(awsEnv.EC2API.DescribeInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should not call CreateTags for instances in a zonally shifted AZ", func() {
			err := awsEnv.InstanceProvider.CreateTags(ctx, instanceID, map[string]string{"test-key": "test-value"})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("zonally shifted"))
			Expect(awsEnv.EC2API.CreateTagsBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should emit a zone-dimensioned termination failure metric when TerminateInstances errors", func() {
			// Store an instance in a non-shifted zone so Delete proceeds to TerminateInstances.
			ec2Instance := test.EC2Instance(ec2types.Instance{
				Placement: &ec2types.Placement{
					AvailabilityZone:   aws.String("test-zone-1b"),
					AvailabilityZoneId: aws.String("tstz1-1b"),
				},
			})
			id := aws.ToString(ec2Instance.InstanceId)
			awsEnv.EC2API.Instances.Store(id, ec2Instance)
			_, err := awsEnv.InstanceProvider.Get(ctx, id)
			Expect(err).ToNot(HaveOccurred())

			// Make TerminateInstances fail on every call. The batcher issues an aggregate
			// call followed by a per-instance retry, so the error must persist across calls.
			awsEnv.EC2API.TerminateInstancesBehavior.Error.Set(fmt.Errorf("RequestLimitExceeded"), fake.MaxCalls(0))

			labels := map[string]string{
				"zone":    "test-zone-1b",
				"zone_id": "tstz1-1b",
			}
			before := counterValue("karpenter_cloudprovider_instance_termination_failures_total", labels)

			err = awsEnv.InstanceProvider.Delete(ctx, id)
			Expect(err).To(HaveOccurred())

			// Exactly 1, not more: the batcher's internal aggregate+retry is invisible to Delete,
			// which increments the counter once.
			after := counterValue("karpenter_cloudprovider_instance_termination_failures_total", labels)
			Expect(after - before).To(Equal(float64(1)))
		})
		Context("Cache Miss", func() {
			// When the instance cache is cold, Get() calls DescribeInstances which populates
			// the cache with zone information. Delete() benefits from this since it calls Get()
			// first, so the zonal shift guard still applies. CreateTags() does not call Get(),
			// so its guard depends on a warm cache.
			var uncachedInstanceID string
			BeforeEach(func() {
				ec2Instance := test.EC2Instance(ec2types.Instance{
					Placement: &ec2types.Placement{
						AvailabilityZone:   aws.String("test-zone-1a"),
						AvailabilityZoneId: aws.String("tstz1-1a"),
					},
				})
				uncachedInstanceID = aws.ToString(ec2Instance.InstanceId)
				// Store in EC2 but do NOT call Get() to populate the instance cache
				awsEnv.EC2API.Instances.Store(uncachedInstanceID, ec2Instance)
				awsEnv.EC2API.DescribeInstancesBehavior.CalledWithInput.Reset()
				awsEnv.EC2API.TerminateInstancesBehavior.CalledWithInput.Reset()
				awsEnv.EC2API.CreateTagsBehavior.CalledWithInput.Reset()
			})
			It("should not call TerminateInstances even with a cold cache since Delete calls Get first", func() {
				err := awsEnv.InstanceProvider.Delete(ctx, uncachedInstanceID)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("zonally shifted"))
				// DescribeInstances is called by Get() inside Delete() to fetch instance data
				Expect(awsEnv.EC2API.DescribeInstancesBehavior.CalledWithInput.Len()).To(Equal(1))
				Expect(awsEnv.EC2API.TerminateInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			})
			It("should not call RebootInstances even with a cold cache since Reboot calls Get first", func() {
				err := awsEnv.InstanceProvider.Reboot(ctx, uncachedInstanceID, "op-1")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("zonally shifted"))
				Expect(awsEnv.EC2API.DescribeInstancesBehavior.CalledWithInput.Len()).To(Equal(1))
				Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			})
			It("should proceed with CreateTags when instance is not in the cache", func() {
				err := awsEnv.InstanceProvider.CreateTags(ctx, uncachedInstanceID, map[string]string{"test-key": "test-value"})
				Expect(err).ToNot(HaveOccurred())
				Expect(awsEnv.EC2API.CreateTagsBehavior.CalledWithInput.Len()).To(Equal(1))
			})
		})
	})
	Context("ModifyCapacityReservationTarget", func() {
		// Rollback safety rests on this shape: released versions classify capacity-reservations-only and covered as reserved.
		It("should re-target the instance with preference capacity-reservations-only", func() {
			ec2Instance := test.EC2Instance(ec2types.Instance{})
			awsEnv.EC2API.Instances.Store(aws.ToString(ec2Instance.InstanceId), ec2Instance)
			Expect(awsEnv.InstanceProvider.ModifyCapacityReservationTarget(ctx, aws.ToString(ec2Instance.InstanceId), "cr-1")).To(Succeed())
			Expect(awsEnv.EC2API.ModifyInstanceCapacityReservationAttributesBehavior.CalledWithInput.Pop().CapacityReservationSpecification).To(Equal(&ec2types.CapacityReservationSpecification{
				CapacityReservationPreference: ec2types.CapacityReservationPreferenceCapacityReservationsOnly,
				CapacityReservationTarget:     &ec2types.CapacityReservationTarget{CapacityReservationId: aws.String("cr-1")},
			}))
			inst, err := awsEnv.InstanceProvider.Get(ctx, aws.ToString(ec2Instance.InstanceId), instance.SkipCache)
			Expect(err).ToNot(HaveOccurred())
			Expect(inst.CapacityType).To(Equal(karpv1.CapacityTypeReserved))
		})
	})
	Context("Cache Eviction", func() {
		It("should evict cached instances that are no longer returned by List", func() {
			// Store an instance in EC2 with the required tags for List() to find it
			ec2Instance := test.EC2Instance(ec2types.Instance{
				Placement: &ec2types.Placement{
					AvailabilityZone:   aws.String("test-zone-1a"),
					AvailabilityZoneId: aws.String("tstz1-1a"),
				},
				Tags: []ec2types.Tag{
					{Key: aws.String(v1.NodePoolTagKey), Value: aws.String("default")},
					{Key: aws.String(v1.LabelNodeClass), Value: aws.String("default")},
					{Key: aws.String(v1.EKSClusterNameTagKey), Value: aws.String(options.FromContext(ctx).ClusterName)},
				},
			})
			id := aws.ToString(ec2Instance.InstanceId)
			awsEnv.EC2API.Instances.Store(id, ec2Instance)

			// Populate the cache via Get
			inst, err := awsEnv.InstanceProvider.Get(ctx, id)
			Expect(err).ToNot(HaveOccurred())
			Expect(inst.ID).To(Equal(id))

			// Remove the instance from EC2 (simulates spot reclaim)
			awsEnv.EC2API.Instances.Delete(id)

			// Call List — this should evict the stale cache entry
			_, err = awsEnv.InstanceProvider.List(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Now Get without SkipCache should go to EC2 and return NotFound
			_, err = awsEnv.InstanceProvider.Get(ctx, id)
			Expect(err).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
		})
		It("should not evict cached instances in a zonally shifted AZ when not returned by List", func() {
			// Store an instance in the shifted zone and populate the cache
			ec2Instance := test.EC2Instance(ec2types.Instance{
				Placement: &ec2types.Placement{
					AvailabilityZone:   aws.String("test-zone-1a"),
					AvailabilityZoneId: aws.String("tstz1-1a"),
				},
				Tags: []ec2types.Tag{
					{Key: aws.String(v1.NodePoolTagKey), Value: aws.String("default")},
					{Key: aws.String(v1.LabelNodeClass), Value: aws.String("default")},
					{Key: aws.String(v1.EKSClusterNameTagKey), Value: aws.String(options.FromContext(ctx).ClusterName)},
				},
			})
			id := aws.ToString(ec2Instance.InstanceId)
			awsEnv.EC2API.Instances.Store(id, ec2Instance)

			// Populate the cache via Get
			inst, err := awsEnv.InstanceProvider.Get(ctx, id)
			Expect(err).ToNot(HaveOccurred())
			Expect(inst.ID).To(Equal(id))

			// Remove the instance from EC2
			awsEnv.EC2API.Instances.Delete(id)

			// Activate a zonal shift for tstz1-1a
			awsEnv.ARCZonalShiftAPI.GetManagedResourceBehavior.Output.Set(&arczonalshift.GetManagedResourceOutput{
				ZonalShifts: []arczonalshifttypes.ZonalShiftInResource{
					{
						AwayFrom:      aws.String("tstz1-1a"),
						ExpiryTime:    aws.Time(time.Now().Add(time.Hour)),
						AppliedStatus: arczonalshifttypes.AppliedStatusApplied,
					},
				},
			})
			Expect(awsEnv.ZonalShiftProvider.UpdateZonalShifts(ctx)).To(Succeed())

			// List should NOT evict because the zone is shifted
			_, err = awsEnv.InstanceProvider.List(ctx)
			Expect(err).ToNot(HaveOccurred())

			// Get without SkipCache should still return the cached instance
			inst, err = awsEnv.InstanceProvider.Get(ctx, id)
			Expect(err).ToNot(HaveOccurred())
			Expect(inst.ID).To(Equal(id))
		})
	})
	Context("Zonal Override Filtering", func() {
		var instanceProvider *instance.DefaultProvider
		var mockLTProvider *mockLaunchTemplateProvider
		BeforeEach(func() {
			mockLTProvider = &mockLaunchTemplateProvider{}
			instanceProvider = instance.NewDefaultProvider(
				ctx,
				fake.DefaultRegion,
				events.NewRecorder(&record.FakeRecorder{}),
				awsEnv.EC2API,
				awsEnv.UnavailableOfferingsCache,
				awsEnv.SubnetProvider,
				mockLTProvider,
				awsEnv.CapacityReservationProvider,
				awsEnv.PlacementGroupProvider,
				awsEnv.ZonalShiftProvider,
				cache.New(cache.NoExpiration, cache.NoExpiration),
			)
		})
		It("should restrict fleet overrides to matching zone when Zone is set", func() {
			ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			mockLTProvider.launchTemplates = []*launchtemplate.LaunchTemplate{
				{Name: "lt-zone-scoped", ID: "lt-zone-scoped", Version: "1", Zone: "test-zone-1a", InstanceTypes: instanceTypes, ImageID: "ami-test"},
			}
			awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
				Instances: []ec2types.CreateFleetInstance{{
					InstanceIds:  []string{fake.InstanceID()},
					InstanceType: "m5.xlarge",
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							SubnetId:         lo.ToPtr("subnet-test1"),
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				}},
			})

			_, err = instanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
			Expect(err).ToNot(HaveOccurred())

			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			for _, ltConfig := range createFleetInput.LaunchTemplateConfigs {
				for _, override := range ltConfig.Overrides {
					Expect(lo.FromPtr(override.AvailabilityZone)).To(Equal("test-zone-1a"))
					Expect(override.SubnetId).To(BeNil())
				}
			}
		})
		It("should return error when Zone has no matching subnet", func() {
			ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			mockLTProvider.launchTemplates = []*launchtemplate.LaunchTemplate{
				{Name: "lt-no-zone", ID: "lt-no-zone", Version: "1", Zone: "test-zone-nonexistent", InstanceTypes: instanceTypes, ImageID: "ami-test"},
			}

			_, err = instanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no capacity offerings"))
		})
		It("should use all subnets when Zone is empty", func() {
			ExpectApplied(ctx, env.Client, nodeClaim, nodePool, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			instanceTypes, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
			Expect(err).ToNot(HaveOccurred())

			mockLTProvider.launchTemplates = []*launchtemplate.LaunchTemplate{
				{Name: "lt-no-zone", ID: "lt-no-zone", Version: "1", Zone: "", InstanceTypes: instanceTypes, ImageID: "ami-test"},
			}
			awsEnv.EC2API.CreateFleetBehavior.Output.Set(&ec2.CreateFleetOutput{
				Instances: []ec2types.CreateFleetInstance{{
					InstanceIds:  []string{fake.InstanceID()},
					InstanceType: "m5.xlarge",
					LaunchTemplateAndOverrides: &ec2types.LaunchTemplateAndOverridesResponse{
						Overrides: &ec2types.FleetLaunchTemplateOverrides{
							SubnetId:         lo.ToPtr("subnet-test1"),
							AvailabilityZone: lo.ToPtr("test-zone-1a"),
						},
					},
				}},
			})

			_, err = instanceProvider.Create(ctx, nodeClass, nodeClaim, nil, instanceTypes)
			Expect(err).ToNot(HaveOccurred())

			Expect(awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Len()).To(Equal(1))
			createFleetInput := awsEnv.EC2API.CreateFleetBehavior.CalledWithInput.Pop()
			zones := sets.New[string]()
			for _, ltConfig := range createFleetInput.LaunchTemplateConfigs {
				for _, override := range ltConfig.Overrides {
					zones.Insert(lo.FromPtr(override.AvailabilityZone))
					Expect(override.SubnetId).ToNot(BeNil())
				}
			}
			Expect(zones.Len()).To(BeNumerically(">", 1))
		})
	})
})

// staticEFAProvider is an efa.Provider that always returns its own value.
type staticEFAProvider bool

func (s staticEFAProvider) Enabled(*karpv1.NodeClaim, *v1.EC2NodeClass) bool { return bool(s) }

type mockLaunchTemplateProvider struct {
	launchTemplates []*launchtemplate.LaunchTemplate
}

func (m *mockLaunchTemplateProvider) EnsureAll(_ context.Context, _ *v1.EC2NodeClass, _ *karpv1.NodeClaim,
	_ []*corecloudprovider.InstanceType, _ string, _ map[string]string, _ string) ([]*launchtemplate.LaunchTemplate, error) {
	return m.launchTemplates, nil
}

func (m *mockLaunchTemplateProvider) DeleteAll(_ context.Context, _ *v1.EC2NodeClass) error {
	return nil
}

func (m *mockLaunchTemplateProvider) InvalidateCache(_ context.Context, _ string, _ string) {}

func (m *mockLaunchTemplateProvider) ResolveClusterCIDR(_ context.Context) error {
	return nil
}

func (m *mockLaunchTemplateProvider) CreateAMIOptions(_ context.Context, _ *v1.EC2NodeClass, _ map[string]string, _ map[string]string) (*amifamily.Options, error) {
	return nil, nil
}
