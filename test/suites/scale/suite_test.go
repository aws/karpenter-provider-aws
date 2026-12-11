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

package scale_test

import (
	"testing"
	"time"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/aws"
	"github.com/aws/karpenter-provider-aws/test/suites/scale"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestScale(t *testing.T) {
	RegisterFailHandler(Fail)
	BeforeSuite(func() {
		scale.Env = aws.NewEnvironment(t, v1.LabelOptions(), v1.DefaultTagKeys())
		scale.Env.ExpectPrefixDelegationEnabled()
		SetDefaultEventuallyTimeout(time.Hour)
	})
	AfterSuite(func() {
		scale.Env.ExpectPrefixDelegationDisabled()
		scale.Env.Stop()
	})
	RunSpecs(t, "Scale")
}

var _ = BeforeEach(func() {
	scale.Env.BeforeEach()
})
var _ = AfterEach(func() { scale.Env.Cleanup() })
var _ = AfterEach(func() {
	scale.Env.AfterEach()
})

var _ = scale.RegisterTests()
