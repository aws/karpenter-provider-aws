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

package operator

import (
	"context"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/samber/lo"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/metrics"
)

const (
	awsAPISubsystem = "aws_api"
	serviceLabel    = "service"
	actionLabel     = "action"
	codeLabel       = "code"
)

var (
	serviceMetricLabel = opmetrics.Label{Name: serviceLabel, Help: "The AWS service, for example EC2 or SSM."}
	actionMetricLabel  = opmetrics.Label{Name: actionLabel, Help: "The AWS API action, for example DescribeCapacityReservations."}
	codeMetricLabel    = opmetrics.Label{Name: codeLabel, Help: "The AWS error code, for example InsufficientInstanceCapacity or UnauthorizedOperation."}
)

var (
	// APIRequestThrottles counts throttled AWS API attempts, including ones the SDK retried successfully.
	APIRequestThrottles = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: awsAPISubsystem,
			Name:      "request_throttles_total",
			Help:      "Number of AWS API request attempts throttled by AWS, including attempts the SDK retried successfully. Labeled by service and action.",
		},
		[]opmetrics.Label{serviceMetricLabel, actionMetricLabel},
		opmetrics.Beta,
	)
	// APIRequestErrors counts AWS API attempts that failed with an error other than throttling.
	APIRequestErrors = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: awsAPISubsystem,
			Name:      "request_errors_total",
			Help:      "Number of AWS API request attempts that failed with an error other than throttling, including attempts the SDK retried. Labeled by service, action and the AWS error code.",
		},
		[]opmetrics.Label{serviceMetricLabel, actionMetricLabel, codeMetricLabel},
		opmetrics.Beta,
	)
)

// WithAPIErrorMetrics counts every AWS API attempt that fails, by AWS error code. It runs after the SDK's Retry
// middleware, so throttled attempts the SDK retries successfully are counted too; aws_sdk_go_request_total only
// sees each request's final status.
func WithAPIErrorMetrics(stack *middleware.Stack) error {
	return stack.Finalize.Add(middleware.FinalizeMiddlewareFunc("KarpenterAPIErrorMetrics", func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleFinalize(ctx, in)
		if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
			service, action := awsmiddleware.GetServiceID(ctx), awsmiddleware.GetOperationName(ctx)
			if _, throttled := retry.DefaultThrottleErrorCodes[apiErr.ErrorCode()]; throttled {
				APIRequestThrottles.Inc(map[string]string{serviceLabel: service, actionLabel: action})
			} else {
				APIRequestErrors.Inc(map[string]string{serviceLabel: service, actionLabel: action, codeLabel: apiErr.ErrorCode()})
			}
		}
		return out, md, err
	}), middleware.After)
}
