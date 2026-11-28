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

package aws

import (
	"context"
	"fmt"
	"os"
	"testing"

	servicearczonalshift "github.com/aws/aws-sdk-go-v2/service/arczonalshift"
	"k8s.io/utils/clock"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	"github.com/aws/karpenter-provider-aws/pkg/providers/arczonalshift"

	"github.com/aws/amazon-vpc-resource-controller-k8s/apis/vpcresources/v1beta1"
	"github.com/aws/aws-sdk-go-v2/aws"
	config "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/fis"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	servicesqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/timestreamwrite"

	. "github.com/onsi/ginkgo/v2"
	"github.com/samber/lo"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/env"
	"sigs.k8s.io/karpenter/pkg/labels"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	"github.com/aws/karpenter-provider-aws/pkg/providers/sqs"
	"github.com/aws/karpenter-provider-aws/pkg/test"
	"github.com/aws/karpenter-provider-aws/test/pkg/environment/common"
)

func init() {
	lo.Must0(v1beta1.AddToScheme(scheme.Scheme)) // add scheme for the security group policy CRD
}

var WindowsDefaultImage = "mcr.microsoft.com/oss/kubernetes/pause:3.9"

var EphemeralInitContainerImage = "alpine"

type Environment struct {
	*common.Environment
	Region string

	STSAPI           *sts.Client
	EC2API           *ec2.Client
	SSMAPI           *ssm.Client
	IAMAPI           *iam.Client
	FISAPI           *fis.Client
	EKSAPI           *eks.Client
	ARCZONALSHIFTAPI *servicearczonalshift.Client
	TimeStreamAPI    sdk.TimestreamWriteAPI

	SQSProvider              sqs.Provider
	NoInterruptionQueueCause string
	ZonalShiftProvider       arczonalshift.Provider

	ClusterName       string
	ClusterEndpoint   string
	InterruptionQueue string
	PrivateCluster    bool
	ZoneInfo          []ZoneInfo
	EBSCSIDriver      EBSCSIDriver

	RevalidateNodeClass func(*v1.EC2NodeClass)
	SubnetIDs           []string
	SecurityGroupIDs    []string
}

type ZoneInfo struct {
	Zone     string
	ZoneID   string
	ZoneType string
}

// NewEnvironment registers labelOptions and tagKeys, the label policy and tag keys of the Karpenter controller under
// test, with v1.Register, and connects to the cluster. Expectations that simulate scheduling read the label registry,
// so it is registered once per test process.
func NewEnvironment(t *testing.T, labelOptions []labels.Option, tagKeys v1.TagKeys) *Environment {
	if err := v1.Register(labelOptions, tagKeys); err != nil {
		t.Fatalf("registering label options and tag keys: %v", err)
	}
	env := common.NewEnvironment(t)
	cfg := lo.Must(config.LoadDefaultConfig(env.Context))

	awsEnv := &Environment{
		Region:      cfg.Region,
		Environment: env,

		STSAPI:           sts.NewFromConfig(cfg),
		EC2API:           ec2.NewFromConfig(cfg),
		SSMAPI:           ssm.NewFromConfig(cfg),
		IAMAPI:           iam.NewFromConfig(cfg),
		FISAPI:           fis.NewFromConfig(cfg),
		EKSAPI:           eks.NewFromConfig(cfg),
		ARCZONALSHIFTAPI: servicearczonalshift.NewFromConfig(cfg),
		TimeStreamAPI:    GetTimeStreamAPI(env.Context, cfg),

		ClusterName:     lo.Must(os.LookupEnv("CLUSTER_NAME")),
		ClusterEndpoint: lo.Must(os.LookupEnv("CLUSTER_ENDPOINT")),
		EBSCSIDriver:    DefaultEBSCSIDriver,

		NoInterruptionQueueCause: "INTERRUPTION_QUEUE is not set",
	}

	if _, awsEnv.PrivateCluster = os.LookupEnv("PRIVATE_CLUSTER"); awsEnv.PrivateCluster {
		WindowsDefaultImage = fmt.Sprintf("857221689048.dkr.ecr.%s.amazonaws.com/k8s/pause:3.6", awsEnv.Region)
		EphemeralInitContainerImage = fmt.Sprintf("857221689048.dkr.ecr.%s.amazonaws.com/ecr-public/docker/library/alpine:latest", awsEnv.Region)
		coretest.DefaultImage = fmt.Sprintf("857221689048.dkr.ecr.%s.amazonaws.com/ecr-public/eks-distro/kubernetes/pause:3.2", awsEnv.Region)
	}
	// Initialize the provider only if the INTERRUPTION_QUEUE environment variable is defined
	if v, ok := os.LookupEnv("INTERRUPTION_QUEUE"); ok {
		sqsapi := servicesqs.NewFromConfig(cfg)
		out := lo.Must(sqsapi.GetQueueUrl(env.Context, &servicesqs.GetQueueUrlInput{QueueName: aws.String(v)}))
		awsEnv.SQSProvider = lo.Must(sqs.NewDefaultProvider(sqsapi, lo.FromPtr(out.QueueUrl)))
	}
	// Initialize the Zonal Shift Provider only if the ENABLE_ZONAL_SHIFT environment variable is true
	// This is where all the AWS set up happens. Will need to make an ARC Client in the test using the env
	if v, ok := os.LookupEnv("ENABLE_ZONAL_SHIFT"); ok && v == "true" {
		inputDC := eks.DescribeClusterInput{Name: &awsEnv.ClusterName}
		outDC := lo.Must(awsEnv.EKSAPI.DescribeCluster(env.Context, &inputDC))
		clk := clock.RealClock{}
		awsEnv.ZonalShiftProvider = arczonalshift.NewProvider(awsEnv.ARCZONALSHIFTAPI, clk, lo.FromPtr(outDC.Cluster.Arn))
	}
	// Populate ZoneInfo for all AZs in the region
	awsEnv.ZoneInfo = lo.Map(lo.Must(awsEnv.EC2API.DescribeAvailabilityZones(env.Context, &ec2.DescribeAvailabilityZonesInput{})).AvailabilityZones, func(zone ec2types.AvailabilityZone, _ int) ZoneInfo {
		return ZoneInfo{
			Zone:     lo.FromPtr(zone.ZoneName),
			ZoneID:   lo.FromPtr(zone.ZoneId),
			ZoneType: lo.FromPtr(zone.ZoneType),
		}
	})
	return awsEnv
}

func GetTimeStreamAPI(ctx context.Context, cfg aws.Config) sdk.TimestreamWriteAPI {
	if lo.Must(env.GetBool("ENABLE_METRICS", false)) {
		By("enabling metrics firing for this suite")
		timeCfg := cfg.Copy()
		timeCfg.Region = env.GetString("METRICS_REGION", metricsDefaultRegion)
		return timestreamwrite.NewFromConfig(timeCfg)
	}
	return &NoOpTimeStreamAPI{}
}

func (env *Environment) DefaultEC2NodeClass() *v1.EC2NodeClass {
	nodeClass := test.EC2NodeClass()
	nodeClass.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "al2023@latest"}}
	nodeClass.Spec.Tags = map[string]string{
		"testing/cluster": env.ClusterName,
	}
	nodeClass.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
		{
			Tags: map[string]string{"karpenter.sh/discovery": env.ClusterName},
		},
	}
	nodeClass.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
		{
			Tags: map[string]string{"karpenter.sh/discovery": env.ClusterName},
		},
	}
	if env.PrivateCluster {
		nodeClass.Spec.Role = ""
		nodeClass.Spec.InstanceProfile = lo.ToPtr(fmt.Sprintf("KarpenterNodeInstanceProfile-%s", env.ClusterName))
		return nodeClass
	}
	nodeClass.Spec.Role = fmt.Sprintf("KarpenterNodeRole-%s", env.ClusterName)
	return nodeClass
}

func (env *Environment) MutateNodeClassForRevalidation(nodeClass *v1.EC2NodeClass) {
	if env.RevalidateNodeClass != nil {
		env.RevalidateNodeClass(nodeClass)
		return
	}
	nodeClass.Spec.MetadataOptions.HTTPPutResponseHopLimit = lo.ToPtr(lo.FromPtr(nodeClass.Spec.MetadataOptions.HTTPPutResponseHopLimit) + 1)
}
