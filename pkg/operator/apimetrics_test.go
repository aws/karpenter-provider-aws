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

package operator_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go/middleware"
	opmiddleware "github.com/awslabs/operatorpkg/aws/middleware"

	awscontext "github.com/aws/karpenter-provider-aws/pkg/operator"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

func ec2Error(code string) string {
	return fmt.Sprintf(`<Response><Errors><Error><Code>%s</Code><Message>test</Message></Error></Errors><RequestID>r</RequestID></Response>`, code)
}

// apiMetricsClient returns an EC2 client against server that retries immediately, with the API error metrics middleware.
func apiMetricsClient(server *httptest.Server, apiOptions ...func(*middleware.Stack) error) *ec2.Client {
	return ec2.New(ec2.Options{
		Region:       "us-west-2",
		BaseEndpoint: aws.String(server.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		Retryer:      immediateRetryer(),
		APIOptions:   append(apiOptions, awscontext.WithAPIErrorMetrics),
	})
}

func immediateRetryer() aws.Retryer {
	return retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = 5
		o.RateLimiter = ratelimit.None
		o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
	})
}

func counterValue(name string, labels map[string]string) float64 {
	if m, ok := FindMetricWithLabelValues(name, labels); ok {
		return m.GetCounter().GetValue()
	}
	return 0
}

var _ = Describe("AWS API error metrics", func() {
	It("should count throttled attempts that the SDK retried successfully", func() {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, ec2Error("RequestLimitExceeded"))
				return
			}
			fmt.Fprint(w, `<DescribeCapacityReservationsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId><capacityReservationSet/></DescribeCapacityReservationsResponse>`)
		}))
		defer server.Close()
		labels := map[string]string{"service": "EC2", "action": "DescribeCapacityReservations"}
		before := counterValue("karpenter_aws_api_request_throttles_total", labels)

		_, err := apiMetricsClient(server).DescribeCapacityReservations(ctx, &ec2.DescribeCapacityReservationsInput{})
		Expect(err).ToNot(HaveOccurred())
		Expect(calls.Load()).To(BeNumerically("==", 3))
		Expect(counterValue("karpenter_aws_api_request_throttles_total", labels) - before).To(BeNumerically("==", 2))
	})
	It("should count other errors by AWS error code, and not as throttles", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, ec2Error("UnauthorizedOperation"))
		}))
		defer server.Close()
		labels := map[string]string{"service": "EC2", "action": "DescribeInstances"}
		errLabels := map[string]string{"service": "EC2", "action": "DescribeInstances", "code": "UnauthorizedOperation"}
		throttlesBefore, errorsBefore := counterValue("karpenter_aws_api_request_throttles_total", labels), counterValue("karpenter_aws_api_request_errors_total", errLabels)

		_, err := apiMetricsClient(server).DescribeInstances(ctx, &ec2.DescribeInstancesInput{})
		Expect(err).To(HaveOccurred())
		Expect(counterValue("karpenter_aws_api_request_errors_total", errLabels) - errorsBefore).To(BeNumerically("==", 1))
		Expect(counterValue("karpenter_aws_api_request_throttles_total", labels) - throttlesBefore).To(BeNumerically("==", 0))
	})
	It("should count a 503 that isn't throttling as an error, not a throttle", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, ec2Error("Unavailable"))
		}))
		defer server.Close()
		labels := map[string]string{"service": "EC2", "action": "DescribeSubnets"}
		errLabels := map[string]string{"service": "EC2", "action": "DescribeSubnets", "code": "Unavailable"}
		throttlesBefore, errorsBefore := counterValue("karpenter_aws_api_request_throttles_total", labels), counterValue("karpenter_aws_api_request_errors_total", errLabels)

		_, err := apiMetricsClient(server).DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{})
		Expect(err).To(HaveOccurred())
		// Unavailable is retryable, so every attempt counts.
		Expect(counterValue("karpenter_aws_api_request_errors_total", errLabels) - errorsBefore).To(BeNumerically("==", 5))
		Expect(counterValue("karpenter_aws_api_request_throttles_total", labels) - throttlesBefore).To(BeNumerically("==", 0))
	})
	It("should count a throttle that a service returns as a 400, such as SSM", func() {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"__type":"ThrottlingException","message":"Rate exceeded"}`)
				return
			}
			fmt.Fprint(w, `{"Parameter":{"Name":"p","Value":"v"}}`)
		}))
		defer server.Close()
		client := ssm.New(ssm.Options{
			Region:       "us-west-2",
			BaseEndpoint: aws.String(server.URL),
			Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
			Retryer:      immediateRetryer(),
			APIOptions:   []func(*middleware.Stack) error{awscontext.WithAPIErrorMetrics},
		})
		labels := map[string]string{"service": "SSM", "action": "GetParameter"}
		before := counterValue("karpenter_aws_api_request_throttles_total", labels)

		_, err := client.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("p")})
		Expect(err).ToNot(HaveOccurred())
		Expect(counterValue("karpenter_aws_api_request_throttles_total", labels) - before).To(BeNumerically("==", 1))
	})
	It("should still classify errors behind the structured error handler, as the operator wires it", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, ec2Error("RequestLimitExceeded"))
		}))
		defer server.Close()
		labels := map[string]string{"service": "EC2", "action": "DescribeImages"}
		before := counterValue("karpenter_aws_api_request_throttles_total", labels)

		_, err := apiMetricsClient(server, opmiddleware.StructuredErrorHandler).DescribeImages(ctx, &ec2.DescribeImagesInput{})
		Expect(err).To(HaveOccurred())
		Expect(counterValue("karpenter_aws_api_request_throttles_total", labels) - before).To(BeNumerically("==", 5))
	})
})
