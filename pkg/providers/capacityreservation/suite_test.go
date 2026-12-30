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

package capacityreservation_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/test"
	"github.com/aws/karpenter-provider-aws/pkg/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var env *coretest.Environment
var awsEnv *test.Environment

func TestAPIs(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "EC2NodeClass")
}

var _ = BeforeSuite(func() {
	env = coretest.NewEnvironment(
		coretest.WithCRDs(test.DisableCapacityReservationIDValidation(test.RemoveNodeClassTagValidation(apis.CRDs))...),
		coretest.WithCRDs(v1alpha1.CRDs...),
	)
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true)}}))
	ctx = options.ToContext(ctx, test.Options())
	awsEnv = test.NewEnvironment(ctx, env)
})

// NOTE: Tests for different selector terms can be found in the nodeclass reconciler tests
var _ = Describe("Capacity Reservation Provider", func() {
	var discoveryTags map[string]string
	var reservations map[string]int

	BeforeEach(func() {
		discoveryTags = map[string]string{
			"karpenter.sh/discovery": "test",
		}
		crs := []ec2types.CapacityReservation{
			{
				AvailabilityZone:       lo.ToPtr("test-zone-1a"),
				InstanceType:           lo.ToPtr("m5.large"),
				OwnerId:                lo.ToPtr("012345678901"),
				InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
				CapacityReservationId:  lo.ToPtr("cr-m5.large-1a-1"),
				AvailableInstanceCount: lo.ToPtr[int32](10),
				Tags:                   utils.EC2MergeTags(discoveryTags),
				State:                  ec2types.CapacityReservationStateActive,
			},
			{
				AvailabilityZone:       lo.ToPtr("test-zone-1a"),
				InstanceType:           lo.ToPtr("m5.large"),
				OwnerId:                lo.ToPtr("012345678901"),
				InstanceMatchCriteria:  ec2types.InstanceMatchCriteriaTargeted,
				CapacityReservationId:  lo.ToPtr("cr-m5.large-1a-2"),
				AvailableInstanceCount: lo.ToPtr[int32](15),
				Tags:                   utils.EC2MergeTags(discoveryTags),
				State:                  ec2types.CapacityReservationStateActive,
			},
		}
		awsEnv.EC2API.DescribeCapacityReservationsOutput.Set(&ec2.DescribeCapacityReservationsOutput{
			CapacityReservations: crs,
		})
		reservations = make(map[string]int)
		for _, cr := range crs {
			reservations[*cr.CapacityReservationId] = int(*cr.AvailableInstanceCount)
		}
	})
	Context("Queries", func() {
		BeforeEach(func() {
			awsEnv.CapacityReservationCache.Flush()
			awsEnv.EC2API.DescribeCapacityReservationsInputs.Reset()
		})
		idTerms := func(n int, ids ...string) []v1.CapacityReservationSelectorTerm {
			return lo.Times(n, func(i int) v1.CapacityReservationSelectorTerm {
				return v1.CapacityReservationSelectorTerm{ID: ids[i%len(ids)]}
			})
		}
		It("should describe repeated ID terms with one DescribeCapacityReservations call", func() {
			crs, err := awsEnv.CapacityReservationProvider.List(ctx, idTerms(50, "cr-m5.large-1a-1", "cr-m5.large-1a-2")...)
			Expect(err).ToNot(HaveOccurred())
			Expect(crs).To(HaveLen(2))
			Expect(awsEnv.EC2API.DescribeCapacityReservationsInputs.Len()).To(Equal(1))
			input := awsEnv.EC2API.DescribeCapacityReservationsInputs.At(0)
			Expect(input.CapacityReservationIds).To(ConsistOf("cr-m5.large-1a-1", "cr-m5.large-1a-2"))
			Expect(input.Filters).To(ContainElement(ec2types.Filter{Name: lo.ToPtr("state"), Values: []string{string(ec2types.CapacityReservationStateActive)}}))
		})
		It("should serve repeated ID terms from the cache until it expires", func() {
			_, err := awsEnv.CapacityReservationProvider.List(ctx, idTerms(50, "cr-m5.large-1a-1", "cr-m5.large-1a-2")...)
			Expect(err).ToNot(HaveOccurred())
			crs, err := awsEnv.CapacityReservationProvider.List(ctx, idTerms(50, "cr-m5.large-1a-1", "cr-m5.large-1a-2")...)
			Expect(err).ToNot(HaveOccurred())
			Expect(crs).To(HaveLen(2))
			Expect(awsEnv.EC2API.DescribeCapacityReservationsInputs.Len()).To(Equal(1))
		})
		It("should batch at most 100 IDs per call", func() {
			ids := lo.Times(250, func(i int) string { return fmt.Sprintf("cr-%d", i) })
			_, err := awsEnv.CapacityReservationProvider.List(ctx, idTerms(len(ids), ids...)...)
			Expect(err).ToNot(HaveOccurred())
			// The batch window decides where batches split, so 250 IDs take at least 3 calls but only a few more.
			Expect(awsEnv.EC2API.DescribeCapacityReservationsInputs.Len()).To(BeNumerically(">=", 3))
			Expect(awsEnv.EC2API.DescribeCapacityReservationsInputs.Len()).To(BeNumerically("<=", 6))
			awsEnv.EC2API.DescribeCapacityReservationsInputs.ForEach(func(input *ec2.DescribeCapacityReservationsInput) {
				Expect(len(input.CapacityReservationIds)).To(BeNumerically("<=", 100))
			})
		})
		It("should fall back to one call per ID when a batch hits a missing reservation, and keep the rest", func() {
			awsEnv.EC2API.NextError.Set(&smithy.GenericAPIError{Code: "InvalidCapacityReservationId.NotFound", Message: "The capacity reservation ID 'cr-gone' does not exist"})
			crs, err := awsEnv.CapacityReservationProvider.List(ctx, idTerms(3, "cr-m5.large-1a-1", "cr-m5.large-1a-2", "cr-gone")...)
			Expect(err).ToNot(HaveOccurred())
			Expect(lo.Map(crs, func(cr *ec2types.CapacityReservation, _ int) string { return *cr.CapacityReservationId })).To(ConsistOf("cr-m5.large-1a-1", "cr-m5.large-1a-2"))
			Expect(awsEnv.EC2API.DescribeCapacityReservationsInputs.Len()).To(Equal(4))
		})
		It("should return other errors from a batch", func() {
			awsEnv.EC2API.NextError.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded", Message: "Request limit exceeded."})
			_, err := awsEnv.CapacityReservationProvider.List(ctx, idTerms(2, "cr-m5.large-1a-1", "cr-m5.large-1a-2")...)
			Expect(err).To(HaveOccurred())
		})
	})
	Context("Availability Cache", func() {
		It("should sync availability cache when listing reservations", func() {
			crs, err := awsEnv.CapacityReservationProvider.List(ctx, v1.CapacityReservationSelectorTerm{
				Tags: discoveryTags,
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(crs).To(HaveLen(2))
			for id, count := range reservations {
				Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount(id)).To(Equal(count))
			}
		})
		It("should decrement availability when reservation is marked as launched", func() {
			awsEnv.CapacityReservationProvider.SetAvailableInstanceCount("cr-test", 5)
			awsEnv.CapacityReservationProvider.MarkLaunched("cr-test-2")
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount("cr-test")).To(Equal(5))
			awsEnv.CapacityReservationProvider.MarkLaunched("cr-test")
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount("cr-test")).To(Equal(4))
		})
		It("should increment availability when reservation is marked as terminated", func() {
			awsEnv.CapacityReservationProvider.SetAvailableInstanceCount("cr-test", 5)
			awsEnv.CapacityReservationProvider.MarkTerminated("cr-test-2", "i-1")
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount("cr-test")).To(Equal(5))
			awsEnv.CapacityReservationProvider.MarkTerminated("cr-test", "i-2")
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount("cr-test")).To(Equal(6))
		})
		It("should only credit a terminated instance once", func() {
			awsEnv.CapacityReservationProvider.SetAvailableInstanceCount("cr-test", 0)
			awsEnv.CapacityReservationProvider.MarkTerminated("cr-test", "i-dedupe-1")
			awsEnv.CapacityReservationProvider.MarkTerminated("cr-test", "i-dedupe-1")
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount("cr-test")).To(Equal(1))
			awsEnv.CapacityReservationProvider.MarkTerminated("cr-test", "i-dedupe-2")
			Expect(awsEnv.CapacityReservationProvider.GetAvailableInstanceCount("cr-test")).To(Equal(2))
		})
	})
})
