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

package ec2

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/samber/lo"
	clock "k8s.io/utils/clock/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("CallsTotal", func() {
	var client *Client
	BeforeEach(func() {
		CallsTotal.Reset()
		readBackupCompleted := make(chan struct{})
		close(readBackupCompleted)
		client = &Client{rateLimiterProvider: NewNopRateLimiterProvider(), clock: clock.NewFakeClock(time.Now()), readBackupCompleted: readBackupCompleted}
	})
	calls := func(action string, dryRun bool) float64 {
		return testutil.ToFloat64(CallsTotal.WithLabelValues(action, lo.Ternary(dryRun, "true", "false")))
	}

	It("should count every faked call by action and dry run, including calls that fail", func() {
		ctx := context.Background()
		for range 3 {
			_, _ = client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{})
		}
		_, _ = client.DescribeLaunchTemplates(ctx, &ec2.DescribeLaunchTemplatesInput{})
		_, _ = client.CreateLaunchTemplate(ctx, &ec2.CreateLaunchTemplateInput{LaunchTemplateName: lo.ToPtr("lt"), LaunchTemplateData: &ec2types.RequestLaunchTemplateData{}})
		_, _ = client.DeleteLaunchTemplate(ctx, &ec2.DeleteLaunchTemplateInput{LaunchTemplateName: lo.ToPtr("missing")})
		_, _ = client.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{"i-missing"}})
		_, _ = client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{"i-missing"}})
		_, _ = client.RunInstances(ctx, &ec2.RunInstancesInput{DryRun: lo.ToPtr(true)})
		_, _ = client.CreateFleet(ctx, &ec2.CreateFleetInput{DryRun: lo.ToPtr(true)})

		Expect(calls("DescribeInstances", false)).To(Equal(3.0))
		for _, action := range []string{"DescribeLaunchTemplates", "CreateLaunchTemplate", "DeleteLaunchTemplate", "CreateTags", "TerminateInstances"} {
			Expect(calls(action, false)).To(Equal(1.0), action)
		}
		Expect(calls("RunInstances", true)).To(Equal(1.0))
		Expect(calls("CreateFleet", true)).To(Equal(1.0))
		Expect(calls("RunInstances", false)).To(BeZero())
	})
})
