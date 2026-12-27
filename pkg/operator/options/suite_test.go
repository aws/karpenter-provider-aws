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

package options_test

import (
	"context"
	"flag"
	"os"
	"testing"
	"time"

	"github.com/samber/lo"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context

func TestAPIs(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "Options")
}

var _ = Describe("Options", func() {
	var fs *coreoptions.FlagSet
	var opts *options.Options

	BeforeEach(func() {
		fs = &coreoptions.FlagSet{
			FlagSet: flag.NewFlagSet("karpenter", flag.ContinueOnError),
		}
		opts = &options.Options{}
	})
	AfterEach(func() {
		os.Clearenv()
	})

	It("should correctly override default vars when CLI flags are set", func() {
		opts.AddFlags(fs)
		err := opts.Parse(fs,
			"--cluster-ca-bundle", "env-bundle",
			"--cluster-name", "env-cluster",
			"--cluster-endpoint", "https://env-cluster",
			"--pricing-endpoint-region", "us-east-1",
			"--isolated-vpc",
			"--vm-memory-overhead-percent", "0.1",
			"--interruption-queue", "env-cluster",
			"--reserved-enis", "10",
			"--disable-dry-run",
			"--aws-sdk-debug-log",
			"--ami-refresh-interval", "15m",
			"--subnet-refresh-interval", "15m",
			"--security-group-refresh-interval", "15m")
		Expect(err).ToNot(HaveOccurred())
		expectOptionsEqual(opts, test.Options(test.OptionsFields{
			ClusterCABundle:              lo.ToPtr("env-bundle"),
			ClusterName:                  lo.ToPtr("env-cluster"),
			ClusterEndpoint:              lo.ToPtr("https://env-cluster"),
			PricingEndpointRegion:        lo.ToPtr("us-east-1"),
			IsolatedVPC:                  lo.ToPtr(true),
			VMMemoryOverheadPercent:      lo.ToPtr[float64](0.1),
			InterruptionQueue:            lo.ToPtr("env-cluster"),
			ReservedENIs:                 lo.ToPtr(10),
			DisableDryRun:                lo.ToPtr(true),
			AWSSDKDebugLog:               lo.ToPtr(true),
			AMIRefreshInterval:           lo.ToPtr(15 * time.Minute),
			SubnetRefreshInterval:        lo.ToPtr(15 * time.Minute),
			SecurityGroupRefreshInterval: lo.ToPtr(15 * time.Minute),
		}))
	})
	It("should correctly fallback to env vars when CLI flags aren't set", func() {
		os.Setenv("CLUSTER_CA_BUNDLE", "env-bundle")
		os.Setenv("CLUSTER_NAME", "env-cluster")
		os.Setenv("CLUSTER_ENDPOINT", "https://env-cluster")
		os.Setenv("PRICING_ENDPOINT_REGION", "us-east-1")
		os.Setenv("ISOLATED_VPC", "true")
		os.Setenv("VM_MEMORY_OVERHEAD_PERCENT", "0.1")
		os.Setenv("INTERRUPTION_QUEUE", "env-cluster")
		os.Setenv("RESERVED_ENIS", "10")
		os.Setenv("DISABLE_DRY_RUN", "false")
		os.Setenv("AWS_SDK_DEBUG_LOG", "true")
		os.Setenv("AMI_REFRESH_INTERVAL", "30m")
		os.Setenv("SUBNET_REFRESH_INTERVAL", "15m")
		os.Setenv("SECURITY_GROUP_REFRESH_INTERVAL", "15m")

		// Add flags after we set the environment variables so that the parsing logic correctly refers
		// to the new environment variable values
		opts.AddFlags(fs)
		err := opts.Parse(fs)
		Expect(err).ToNot(HaveOccurred())
		expectOptionsEqual(opts, test.Options(test.OptionsFields{
			ClusterCABundle:              lo.ToPtr("env-bundle"),
			ClusterName:                  lo.ToPtr("env-cluster"),
			ClusterEndpoint:              lo.ToPtr("https://env-cluster"),
			PricingEndpointRegion:        lo.ToPtr("us-east-1"),
			IsolatedVPC:                  lo.ToPtr(true),
			VMMemoryOverheadPercent:      lo.ToPtr[float64](0.1),
			InterruptionQueue:            lo.ToPtr("env-cluster"),
			ReservedENIs:                 lo.ToPtr(10),
			DisableDryRun:                lo.ToPtr(false),
			AWSSDKDebugLog:               lo.ToPtr(true),
			AMIRefreshInterval:           lo.ToPtr(30 * time.Minute),
			SubnetRefreshInterval:        lo.ToPtr(15 * time.Minute),
			SecurityGroupRefreshInterval: lo.ToPtr(15 * time.Minute),
		}))
	})

	It("should correctly use default ami-refresh-interval when not specified", func() {
		opts.AddFlags(fs)
		err := opts.Parse(fs, "--cluster-name", "test-cluster")
		Expect(err).ToNot(HaveOccurred())
		Expect(opts.AMIRefreshInterval).To(Equal(time.Minute))
	})

	It("should correctly use default subnet-refresh-interval when not specified", func() {
		opts.AddFlags(fs)
		err := opts.Parse(fs, "--cluster-name", "test-cluster")
		Expect(err).ToNot(HaveOccurred())
		Expect(opts.SubnetRefreshInterval).To(Equal(time.Minute))
	})

	It("should correctly use default security-group-refresh-interval when not specified", func() {
		opts.AddFlags(fs)
		err := opts.Parse(fs, "--cluster-name", "test-cluster")
		Expect(err).ToNot(HaveOccurred())
		Expect(opts.SecurityGroupRefreshInterval).To(Equal(time.Minute))
	})

	Context("FeatureGates", func() {
		BeforeEach(func() {
			opts.AddFlags(fs)
		})
		It("should use defaults when the flag is absent", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.NodeClassCEL).To(BeFalse())
			Expect(opts.FeatureGates.DRANVIDIAGPU).To(BeFalse())
			Expect(opts.FeatureGates.DRAEFA).To(BeFalse())
			Expect(opts.FeatureGates.RebootForRepair).To(BeFalse())
			Expect(opts.FeatureGates.ReservedCapacityMigration).To(BeFalse())
			Expect(opts.FeatureGates.ReplaceRootVolume).To(BeFalse())
		})
		It("should enable ReservedCapacityMigration from the CLI flag", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--aws-feature-gates", "ReservedCapacityMigration=true")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.ReservedCapacityMigration).To(BeTrue())
		})
		It("should enable RebootForRepair from the CLI flag", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--aws-feature-gates", "RebootForRepair=true")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.RebootForRepair).To(BeTrue())
		})
		It("should enable ReplaceRootVolume from the CLI flag", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--aws-feature-gates", "ReplaceRootVolume=true")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.ReplaceRootVolume).To(BeTrue())
			Expect(opts.FeatureGates.RebootForRepair).To(BeFalse())
		})
		DescribeTable("should set the DRA driver gates independently",
			func(gates string, nvidia, efa bool) {
				err := opts.Parse(fs, "--cluster-name", "test-cluster", "--aws-feature-gates", gates)
				Expect(err).ToNot(HaveOccurred())
				Expect(opts.FeatureGates.DRANVIDIAGPU).To(Equal(nvidia))
				Expect(opts.FeatureGates.DRAEFA).To(Equal(efa))
			},
			Entry("NVIDIA only", "DRANVIDIAGPU=true", true, false),
			Entry("EFA only", "DRAEFA=true", false, true),
			Entry("both", "DRANVIDIAGPU=true,DRAEFA=true", true, true),
		)
		It("should set gates from the CLI flag", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--aws-feature-gates", "NodeClassCEL=true")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.NodeClassCEL).To(BeTrue())
		})
		It("should set gates from the AWS_FEATURE_GATES env var", func() {
			os.Setenv("AWS_FEATURE_GATES", "NodeClassCEL=true")
			// Re-register flags so the default picks up the env var we just set.
			fs = &coreoptions.FlagSet{FlagSet: flag.NewFlagSet("karpenter", flag.ContinueOnError)}
			opts.AddFlags(fs)
			err := opts.Parse(fs, "--cluster-name", "test-cluster")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.NodeClassCEL).To(BeTrue())
		})
		It("should let the CLI flag beat the env var", func() {
			os.Setenv("AWS_FEATURE_GATES", "NodeClassCEL=true")
			fs = &coreoptions.FlagSet{FlagSet: flag.NewFlagSet("karpenter", flag.ContinueOnError)}
			opts.AddFlags(fs)
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--aws-feature-gates", "NodeClassCEL=false")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.NodeClassCEL).To(BeFalse())
		})
		It("should keep defaults for gates not listed in the flag", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--aws-feature-gates", "Hello=true")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.NodeClassCEL).To(BeFalse())
		})
		It("should tolerate unknown gates", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--aws-feature-gates", "Hello=true,NodeClassCEL=true,World=false")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.FeatureGates.NodeClassCEL).To(BeTrue())
		})
		DescribeTable("should enable root volume replacement only with both ReplaceRootVolume and the core InPlaceDrift feature gate",
			func(replaceRootVolume, inPlaceDrift, want bool) {
				awsOpts := test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReplaceRootVolume: lo.ToPtr(replaceRootVolume)}})
				gateCtx := coreoptions.ToContext(options.ToContext(ctx, awsOpts), coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{InPlaceDrift: lo.ToPtr(inPlaceDrift)}}))
				Expect(options.ReplaceRootVolumeEnabled(gateCtx)).To(Equal(want))
				// The AWS option keeps the flag's value.
				Expect(options.FromContext(gateCtx).FeatureGates.ReplaceRootVolume).To(Equal(replaceRootVolume))
			},
			Entry("both enabled", true, true, true),
			Entry("InPlaceDrift disabled", true, false, false),
			Entry("ReplaceRootVolume disabled", false, true, false),
			Entry("both disabled", false, false, false),
		)
	})

	Context("Validation", func() {
		BeforeEach(func() {
			opts.AddFlags(fs)
		})
		It("should fail when cluster name is not set", func() {
			err := opts.Parse(fs)
			Expect(err).To(HaveOccurred())
		})
		It("should fail when clusterEndpoint is invalid (not absolute)", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--cluster-endpoint", "00000000000000000000000.gr7.us-west-2.eks.amazonaws.com")
			Expect(err).To(HaveOccurred())
		})
		DescribeTable("should accept supported pricingEndpointRegion",
			func(region string) {
				err := opts.Parse(fs, "--cluster-name", "test-cluster", "--pricing-endpoint-region", region)
				Expect(err).ToNot(HaveOccurred())
			},
			Entry("US endpoint", "us-east-1"),
			Entry("Asia Pacific endpoint", "ap-south-1"),
			Entry("Europe endpoint", "eu-central-1"),
			Entry("China endpoint", "cn-northwest-1"),
			Entry("European isolated endpoint", "eu-isoe-west-1"),
			Entry("European sovereign endpoint", "eusc-de-east-1"),
			Entry("US isolated endpoint", "us-iso-east-1"),
			Entry("US isolated B endpoint", "us-isob-east-1"),
			Entry("US isolated F endpoint", "us-isof-south-1"),
		)
		DescribeTable("should fail when pricingEndpointRegion is invalid",
			func(region string) {
				err := opts.Parse(fs, "--cluster-name", "test-cluster", "--pricing-endpoint-region", region)
				Expect(err).To(HaveOccurred())
			},
			Entry("unsupported endpoint region", "us-west-2"),
			Entry("URL", "https://api.pricing.us-east-1.amazonaws.com"),
			Entry("uppercase", "US-EAST-1"),
			Entry("whitespace", " us-east-1"),
		)
		It("should fail when vmMemoryOverheadPercent is negative", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--vm-memory-overhead-percent", "-0.01")
			Expect(err).To(HaveOccurred())
		})
		It("should fail when reservedENIs is negative", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--reserved-enis", "-1")
			Expect(err).To(HaveOccurred())
		})
		It("should fail when ami-refresh-interval is less than 1m", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--ami-refresh-interval", "30s")
			Expect(err).To(HaveOccurred())
		})
		It("should fail when subnet-refresh-interval is less than 1m", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--subnet-refresh-interval", "30s")
			Expect(err).To(HaveOccurred())
		})
		It("should fail when security-group-refresh-interval is less than 1m", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster", "--security-group-refresh-interval", "30s")
			Expect(err).To(HaveOccurred())
		})
		It("should use default ephemeral storage sizing settings when not specified", func() {
			err := opts.Parse(fs, "--cluster-name", "test-cluster")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.EphemeralStorageOverhead).To(Equal(options.DefaultEphemeralStorageOverhead))
			Expect(opts.EphemeralStorageMinVolumeSize).To(Equal(options.DefaultEphemeralStorageMinVolumeSize))
		})
		It("should accept custom ephemeral storage sizing settings from CLI flags and env vars", func() {
			os.Setenv("EPHEMERAL_STORAGE_OVERHEAD", "25Gi")
			os.Setenv("EPHEMERAL_STORAGE_MIN_VOLUME_SIZE", "30Gi")
			fs = &coreoptions.FlagSet{FlagSet: flag.NewFlagSet("karpenter", flag.ContinueOnError)}
			opts.AddFlags(fs)
			err := opts.Parse(fs, "--cluster-name", "test-cluster")
			Expect(err).ToNot(HaveOccurred())
			Expect(opts.EphemeralStorageOverhead).To(Equal("25Gi"))
			Expect(opts.EphemeralStorageMinVolumeSize).To(Equal("30Gi"))
		})
		DescribeTable("should reject invalid ephemeral storage sizing settings",
			func(flagName, value string) {
				err := opts.Parse(fs, "--cluster-name", "test-cluster", flagName, value)
				Expect(err).To(HaveOccurred())
			},
			Entry("negative overhead", "--ephemeral-storage-overhead", "-1Gi"),
			Entry("non-quantity overhead", "--ephemeral-storage-overhead", "bad"),
			Entry("zero min volume size", "--ephemeral-storage-min-volume-size", "0Gi"),
			Entry("negative min volume size", "--ephemeral-storage-min-volume-size", "-5Gi"),
			Entry("min volume size above EBS limit", "--ephemeral-storage-min-volume-size", "60000Gi"),
		)
	})
})

func expectOptionsEqual(optsA *options.Options, optsB *options.Options) {
	GinkgoHelper()
	Expect(optsA.ClusterCABundle).To(Equal(optsB.ClusterCABundle))
	Expect(optsA.ClusterName).To(Equal(optsB.ClusterName))
	Expect(optsA.ClusterEndpoint).To(Equal(optsB.ClusterEndpoint))
	Expect(optsA.PricingEndpointRegion).To(Equal(optsB.PricingEndpointRegion))
	Expect(optsA.IsolatedVPC).To(Equal(optsB.IsolatedVPC))
	Expect(optsA.VMMemoryOverheadPercent).To(Equal(optsB.VMMemoryOverheadPercent))
	Expect(optsA.InterruptionQueue).To(Equal(optsB.InterruptionQueue))
	Expect(optsA.ReservedENIs).To(Equal(optsB.ReservedENIs))
	Expect(optsA.DisableDryRun).To(Equal(optsB.DisableDryRun))
	Expect(optsA.AWSSDKDebugLog).To(Equal(optsB.AWSSDKDebugLog))
	Expect(optsA.AMIRefreshInterval).To(Equal(optsB.AMIRefreshInterval))
	Expect(optsA.SubnetRefreshInterval).To(Equal(optsB.SubnetRefreshInterval))
	Expect(optsA.SecurityGroupRefreshInterval).To(Equal(optsB.SecurityGroupRefreshInterval))
	Expect(optsA.EphemeralStorageOverhead).To(Equal(optsB.EphemeralStorageOverhead))
	Expect(optsA.EphemeralStorageMinVolumeSize).To(Equal(optsB.EphemeralStorageMinVolumeSize))
	Expect(optsA.FeatureGates.NodeClassCEL).To(Equal(optsB.FeatureGates.NodeClassCEL))
}
