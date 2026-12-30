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

package rootvolume_test

import (
	"testing"

	"github.com/aws/karpenter-provider-aws/test/pkg/environment/aws"
	"github.com/aws/karpenter-provider-aws/test/suites/rootvolume"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestRootVolume(t *testing.T) {
	RegisterFailHandler(Fail)
	restoreGates := func() {}
	BeforeSuite(func() {
		rootvolume.Env = aws.NewEnvironment(t)
		// Set once for the suite: each spec's BeforeEach persists the current settings, so AfterEach keeps the gates on.
		// Root volume replacement needs both the AWS gate and core's InPlaceDrift gate.
		restoreCore := rootvolume.ExpectInPlaceDriftGate(true)
		restoreAWS := rootvolume.ExpectReplaceRootVolumeGate(true)
		restoreGates = func() { restoreAWS(); restoreCore() }
	})
	AfterSuite(func() {
		restoreGates()
		rootvolume.Env.Stop()
	})
	RunSpecs(t, "RootVolume")
}

var _ = BeforeEach(func() {
	rootvolume.Env.BeforeEach()
	rootvolume.NodeClass = rootvolume.Env.DefaultEC2NodeClass()
	rootvolume.NodePool = rootvolume.Env.DefaultNodePool(rootvolume.NodeClass)
})
var _ = AfterEach(func() { rootvolume.Env.Cleanup() })
var _ = AfterEach(func() { rootvolume.Env.AfterEach() })

var _ = rootvolume.RegisterTests()
