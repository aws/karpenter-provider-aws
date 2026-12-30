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

package pricing_test

import (
	"context"
	"errors"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awspricing "github.com/aws/aws-sdk-go-v2/service/pricing"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	"github.com/aws/karpenter-provider-aws/pkg/providers/pricing"
)

// blockingPricingAPI blocks every GetProducts call until release is closed, like a Pricing API that cannot be reached.
type blockingPricingAPI struct {
	sdk.PricingAPI
	started chan struct{}
	release chan struct{}
}

func (b *blockingPricingAPI) GetProducts(ctx context.Context, _ *awspricing.GetProductsInput, _ ...func(*awspricing.Options)) (*awspricing.GetProductsOutput, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil, errors.New("pricing API unreachable")
}

var _ = Describe("API", func() {
	DescribeTable("should select the endpoint region from the cluster region",
		func(clusterRegion, endpointRegion string) {
			Expect(pricing.NewAPI(aws.Config{Region: clusterRegion}).Options().Region).To(Equal(endpointRegion))
		},
		Entry("default", "us-west-2", "us-east-1"),
		Entry("Asia Pacific", "ap-southeast-2", "ap-south-1"),
		Entry("China", "cn-north-1", "cn-northwest-1"),
		Entry("Europe", "eu-west-1", "eu-central-1"),
	)

	It("should use the endpoint region override without mutating the AWS config", func() {
		cfg := aws.Config{Region: "ap-southeast-2"}

		Expect(pricing.NewAPIWithEndpointRegion(cfg, "us-east-1").Options().Region).To(Equal("us-east-1"))
		Expect(cfg.Region).To(Equal("ap-southeast-2"))
	})
})

var _ = Describe("UpdateOnDemandPricing", func() {
	It("should not block price readers while GetProducts is in flight", func() {
		api := &blockingPricingAPI{started: make(chan struct{}, 2), release: make(chan struct{})}
		provider := pricing.NewDefaultProvider(api, nil, "us-west-2", false)
		updateDone := make(chan error, 1)
		DeferCleanup(func() {
			close(api.release)
			Eventually(updateDone).Should(Receive())
		})

		go func() {
			defer GinkgoRecover()
			updateDone <- provider.UpdateOnDemandPricing(context.Background())
		}()
		Eventually(api.started).Should(Receive())

		readersDone := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(readersDone)
			provider.OnDemandPrice("m5.large")
			provider.InstanceTypes()
		}()
		Eventually(readersDone, 2*time.Second).Should(BeClosed(), "price readers must not wait for the Pricing API call")
	})
})
