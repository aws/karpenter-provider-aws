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
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/arczonalshift"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/awslabs/operatorpkg/aws/middleware"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/logging"
	"github.com/go-logr/logr"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/operator"

	prometheusv2 "github.com/jonathan-innis/aws-sdk-go-prometheus/v2"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	kubeletcel "github.com/aws/karpenter-provider-aws/pkg/cel"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	zonalshiftprovider "github.com/aws/karpenter-provider-aws/pkg/providers/arczonalshift"
	"github.com/aws/karpenter-provider-aws/pkg/providers/capacityreservation"
	"github.com/aws/karpenter-provider-aws/pkg/providers/efa"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instanceprofile"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancestatus"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instancetype"
	"github.com/aws/karpenter-provider-aws/pkg/providers/launchtemplate"
	"github.com/aws/karpenter-provider-aws/pkg/providers/placementgroup"
	"github.com/aws/karpenter-provider-aws/pkg/providers/pricing"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/providers/securitygroup"
	ssmp "github.com/aws/karpenter-provider-aws/pkg/providers/ssm"
	"github.com/aws/karpenter-provider-aws/pkg/providers/subnet"
	"github.com/aws/karpenter-provider-aws/pkg/providers/version"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	DefaultAWSSDKClientTimeout = 4 * time.Minute
)

func init() {
	karpv1.NormalizedLabels = lo.Assign(karpv1.NormalizedLabels, map[string]string{"topology.ebs.csi.aws.com/zone": corev1.LabelTopologyZone})
}

// Operator is injected into the AWS CloudProvider's factories
type Operator struct {
	*operator.Operator
	Config                      aws.Config
	UnavailableOfferingsCache   *awscache.UnavailableOfferings
	SSMCache                    *cache.Cache
	ValidationCache             *awscache.Validation
	RecreationCache             *cache.Cache
	SubnetProvider              subnet.Provider
	SecurityGroupProvider       securitygroup.Provider
	InstanceProfileProvider     instanceprofile.Provider
	AMIProvider                 amifamily.Provider
	AMIResolver                 amifamily.Resolver
	LaunchTemplateProvider      launchtemplate.Provider
	PricingProvider             pricing.Provider
	VersionProvider             *version.DefaultProvider
	InstanceTypesProvider       *instancetype.DefaultProvider
	InstanceProvider            instance.Provider
	InstanceStatusProvider      *instancestatus.DefaultProvider
	RootVolumeProvider          *rootvolume.DefaultProvider
	SSMProvider                 ssmp.Provider
	CapacityReservationProvider capacityreservation.Provider
	PlacementGroupProvider      placementgroup.Provider
	EC2API                      *ec2.Client
	ZonalShiftProvider          zonalshiftprovider.Provider
	CABundle                    *string
	CELEnvironment              *kubeletcel.CELEnvironment
}

func NewOperator(ctx context.Context, operator *operator.Operator) (context.Context, *Operator) {
	cfg := prometheusv2.WithPrometheusMetrics(WithUserAgent(lo.Must(config.LoadDefaultConfig(ctx, config.WithHTTPClient(NewAWSSDKHTTPClient())))), crmetrics.Registry)
	cfg.APIOptions = append(cfg.APIOptions, middleware.StructuredErrorHandler, WithAPIErrorMetrics)
	if cfg.Region == "" {
		log.FromContext(ctx).V(1).Info("retrieving region from IMDS")
		region, err := imds.NewFromConfig(cfg).GetRegion(ctx, nil)
		if err != nil {
			lo.Must0(fmt.Errorf("unable to determine region from IMDS: %w", err))
		}
		cfg.Region = region.Region
	}
	cfg = WithAWSSDKDebugLog(ctx, cfg)
	ec2api := ec2.NewFromConfig(cfg)
	eksapi := eks.NewFromConfig(cfg)
	if err := CheckEC2Connectivity(ctx, ec2api); err != nil {
		log.FromContext(ctx).Error(err, "ec2 api connectivity check failed")
		os.Exit(1)
	}
	log.FromContext(ctx).WithValues("region", cfg.Region).V(1).Info("discovered region")
	pricingEndpointRegion := options.FromContext(ctx).PricingEndpointRegion
	if pricingEndpointRegion != "" {
		log.FromContext(ctx).WithValues("cluster-region", cfg.Region, "pricing-endpoint-region", pricingEndpointRegion).V(1).Info("configured pricing endpoint region")
	}
	clusterEndpoint, err := ResolveClusterEndpoint(ctx, eksapi)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed detecting cluster endpoint")
		os.Exit(1)
	} else {
		log.FromContext(ctx).WithValues("cluster-endpoint", clusterEndpoint).V(1).Info("discovered cluster endpoint")
	}
	kubeDNSIP, err := KubeDNSIP(ctx, operator.KubernetesInterface)
	if err != nil {
		// If we fail to get the kube-dns IP, we don't want to crash because this causes issues with custom DNS setups
		// https://github.com/aws/karpenter-provider-aws/issues/2787
		log.FromContext(ctx).V(1).Info(fmt.Sprintf("unable to detect the IP of the kube-dns service, %s", err))
	} else {
		log.FromContext(ctx).WithValues("kube-dns-ip", kubeDNSIP).V(1).Info("discovered kube dns")
	}
	var zsProvider zonalshiftprovider.Provider
	if options.FromContext(ctx).EnableZonalShift {
		arczonalshiftAPI := arczonalshift.NewFromConfig(cfg)
		clusterArn, err := ValidateZonalShiftEnablement(ctx, eksapi, arczonalshiftAPI)
		if err != nil {
			// Resource is not found/registered in Zonal Shift. Throw an error.
			panic(fmt.Sprintf("Unable to find Cluster %v in Zonal Shift. Please check that the cluster is enabled for Zonal Shift and roles have appropriate permissions %v", clusterArn, err))
		}
		zsProvider = zonalshiftprovider.NewProvider(arczonalshiftAPI, operator.Clock, clusterArn)
	} else {
		zsProvider = zonalshiftprovider.NewNoopProvider()
	}
	unavailableOfferingsCache := awscache.NewUnavailableOfferings()
	ssmCache := cache.New(awscache.SSMCacheTTL, awscache.DefaultCleanupInterval)
	validationCache := awscache.NewValidation(awscache.NewJitteredCache(awscache.ValidationTTL, 5*time.Minute, awscache.DefaultCleanupInterval))
	recreationCache := cache.New(awscache.RecreationTTL, awscache.DefaultCleanupInterval)

	subnetRefreshInterval := options.FromContext(ctx).SubnetRefreshInterval
	subnetIPCacheTTL := max(awscache.AvailableIPAddressTTL, subnetRefreshInterval+(awscache.AvailableIPAddressTTL-awscache.DefaultTTL))
	subnetProvider := subnet.NewDefaultProvider(ec2api, cache.New(subnetRefreshInterval, awscache.DefaultCleanupInterval), cache.New(subnetIPCacheTTL, awscache.DefaultCleanupInterval))
	securityGroupProvider := securitygroup.NewDefaultProvider(ec2api, cache.New(options.FromContext(ctx).SecurityGroupRefreshInterval, awscache.DefaultCleanupInterval))
	instanceProfileProvider := instanceprofile.NewDefaultProvider(
		iam.NewFromConfig(cfg),
		cache.New(awscache.InstanceProfileTTL, awscache.DefaultCleanupInterval),
		cache.New(awscache.DefaultCleanupInterval, awscache.DefaultCleanupInterval),
		cache.New(awscache.ProtectedProfilesTTL, awscache.DefaultCleanupInterval),
		cfg.Region,
	)
	pricingProvider := pricing.NewDefaultProvider(
		pricing.NewAPIWithEndpointRegion(cfg, pricingEndpointRegion),
		ec2api,
		cfg.Region,
		options.FromContext(ctx).IsolatedVPC,
	)
	versionProvider := version.NewDefaultProvider(operator.KubernetesInterface, eksapi)
	// Ensure we're able to hydrate the version before starting any reliant controllers.
	// Version updates are hydrated asynchronously after this, in the event of a failure
	// the previously resolved value will be used.
	lo.Must0(versionProvider.UpdateVersion(ctx))
	ssmProvider := ssmp.NewDefaultProvider(ssm.NewFromConfig(cfg), ssmCache)
	amiProvider := amifamily.NewDefaultProvider(operator.Clock, versionProvider, ssmProvider, ec2api, cache.New(options.FromContext(ctx).AMIRefreshInterval, awscache.DefaultCleanupInterval))
	placementGroupProvider := placementgroup.NewProvider(
		ec2api,
		cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval),
		cache.New(awscache.PlacementGroupAvailabilityTTL, awscache.DefaultCleanupInterval),
	)
	// celEnv is the single shared CEL environment (and compilation cache) for kubelet expression
	// evaluation. It is injected into every component that compiles or evaluates expressions so they
	// share the same environment and cache.
	celEnv := lo.Must(kubeletcel.NewEnvironment())
	// instanceTypeProvider is forward-declared so the resolver's ENI lookup can source live EC2 network
	// info (DescribeInstanceTypes) rather than the static vpclimits table. The closure captures the
	// variable by reference and is only invoked at launch template resolution time, after assignment below.
	var instanceTypeProvider *instancetype.DefaultProvider
	// The instance provider and the launch template resolver share one efa.Provider so their EFA counts agree.
	efaProvider := efa.DefaultProvider{}
	amiResolver := amifamily.NewDefaultResolver(cfg.Region, func(name string) (amifamily.ENILimits, bool) {
		if instanceTypeProvider == nil {
			return amifamily.ENILimits{}, false
		}
		return instanceTypeProvider.ENILimits(name)
	}, celEnv, amifamily.WithEFAProvider(efaProvider))
	caBundle := lo.Must(GetCABundle(ctx, operator.GetConfig()))
	launchTemplateProvider := launchtemplate.NewDefaultProvider(
		ctx,
		cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval),
		ec2api,
		eksapi,
		amiResolver,
		securityGroupProvider,
		subnetProvider,
		placementGroupProvider,
		caBundle,
		operator.Elected(),
		kubeDNSIP,
		clusterEndpoint,
	)
	capacityReservationProvider := capacityreservation.NewProvider(
		ctx,
		ec2api,
		operator.Clock,
		cache.New(awscache.DefaultTTL, awscache.DefaultCleanupInterval),
		cache.New(awscache.CapacityReservationAvailabilityTTL, awscache.DefaultCleanupInterval),
	)
	instanceTypeProvider = instancetype.NewDefaultProvider(
		cache.New(awscache.InstanceTypesZonesAndOfferingsTTL, awscache.DefaultCleanupInterval),
		cache.New(awscache.InstanceTypesZonesAndOfferingsTTL, awscache.DefaultCleanupInterval),
		cache.New(awscache.DiscoveredCapacityCacheTTL, awscache.DefaultCleanupInterval),
		ec2api,
		subnetProvider,
		pricingProvider,
		capacityReservationProvider,
		placementGroupProvider,
		unavailableOfferingsCache,
		instancetype.NewDefaultResolver(cfg.Region, celEnv),
		zsProvider,
		operator.GetClient(),
		celEnv,
	)
	// Ensure we're able to hydrate instance types before starting any reliant controllers.
	// Instance type updates are hydrated asynchronously after this by controllers.
	lo.Must0(instanceTypeProvider.UpdateInstanceTypes(ctx))
	lo.Must0(instanceTypeProvider.UpdateInstanceTypeOfferings(ctx))
	instanceProvider := instance.NewDefaultProvider(
		ctx,
		cfg.Region,
		operator.EventRecorder,
		ec2api,
		unavailableOfferingsCache,
		subnetProvider,
		launchTemplateProvider,
		capacityReservationProvider,
		placementGroupProvider,
		zsProvider,
		// Instance cache entries never expire. The cache is actively refreshed by the garbage
		// collection controller's List() every 2 minutes, and stale entries are evicted by
		// List() for instances no longer returned by EC2. NoExpiration ensures cached instances
		// in zonally shifted AZs remain available for the zonal shift guards in Get(), Delete(),
		// and CreateTags(), even if List() cannot return instances from the impaired AZ.
		cache.New(cache.NoExpiration, cache.NoExpiration),
		validationCache,
		instance.WithEFAProvider(efaProvider),
	)
	instanceStatusProvider := instancestatus.NewDefaultProvider(ec2api, operator.Clock)
	rootVolumeProvider := rootvolume.NewDefaultProvider(
		ctx,
		ec2api,
		operator.Clock,
		options.FromContext(ctx).ClusterName,
		cache.New(awscache.RootVolumeTasksTTL, awscache.DefaultCleanupInterval),
		cache.New(awscache.RootVolumeSnapshotsTTL, awscache.DefaultCleanupInterval),
	)

	// Setup field indexers on instanceID -- used by the interruption and instance status controllers
	SetupIndexers(ctx, operator.Manager)
	return ctx, &Operator{
		Operator:                    operator,
		Config:                      cfg,
		UnavailableOfferingsCache:   unavailableOfferingsCache,
		SSMCache:                    ssmCache,
		ValidationCache:             validationCache,
		RecreationCache:             recreationCache,
		SubnetProvider:              subnetProvider,
		SecurityGroupProvider:       securityGroupProvider,
		InstanceProfileProvider:     instanceProfileProvider,
		AMIProvider:                 amiProvider,
		AMIResolver:                 amiResolver,
		VersionProvider:             versionProvider,
		LaunchTemplateProvider:      launchTemplateProvider,
		PricingProvider:             pricingProvider,
		InstanceTypesProvider:       instanceTypeProvider,
		InstanceProvider:            instanceProvider,
		InstanceStatusProvider:      instanceStatusProvider,
		RootVolumeProvider:          rootVolumeProvider,
		SSMProvider:                 ssmProvider,
		CapacityReservationProvider: capacityReservationProvider,
		PlacementGroupProvider:      placementGroupProvider,
		EC2API:                      ec2api,
		ZonalShiftProvider:          zsProvider,
		CABundle:                    caBundle,
		CELEnvironment:              celEnv,
	}
}

// WithUserAgent adds a karpenter specific user-agent string to AWS session
func WithUserAgent(cfg aws.Config) aws.Config {
	userAgent := fmt.Sprintf("karpenter.sh-%s", operator.Version)
	cfg.APIOptions = append(cfg.APIOptions,
		awsmiddleware.AddUserAgentKey(userAgent),
	)
	return cfg
}

// WithAWSSDKDebugLog logs AWS SDK requests, responses and retries through the controller logger when AWSSDKDebugLog is set
func WithAWSSDKDebugLog(ctx context.Context, cfg aws.Config) aws.Config {
	if !options.FromContext(ctx).AWSSDKDebugLog {
		return cfg
	}
	cfg.ClientLogMode = aws.LogRetries | aws.LogRequestWithBody | aws.LogResponseWithBody
	cfg.Logger = sdkLogger{logger: log.FromContext(ctx)}
	return cfg
}

var sdkLogSecretHeaders = regexp.MustCompile(`(?mi)^(X-Amz-Security-Token|Authorization|X-Aws-Ec2-Metadata-Token):[^\r\n]*`)

type sdkLogger struct {
	logger logr.Logger
}

func (l sdkLogger) Logf(classification logging.Classification, format string, v ...any) {
	msg := sdkLogSecretHeaders.ReplaceAllString(fmt.Sprintf(format, v...), "$1: <redacted>")
	l.logger.WithName("aws-sdk").Info(msg, "classification", string(classification))
}

func (l sdkLogger) WithContext(ctx context.Context) logging.Logger {
	if logger, err := logr.FromContext(ctx); err == nil {
		return sdkLogger{logger: logger}
	}
	return l
}

// CheckEC2Connectivity makes a dry-run call to DescribeInstanceTypes.  If it fails, we provide an early indicator that we
// are having issues connecting to the EC2 API.
func CheckEC2Connectivity(ctx context.Context, api sdk.EC2API) error {
	_, err := api.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{
		DryRun: aws.Bool(true),
	})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "DryRunOperation" {
		return nil
	}
	return err
}

func ResolveClusterEndpoint(ctx context.Context, eksAPI sdk.EKSAPI) (string, error) {
	clusterEndpointFromOptions := options.FromContext(ctx).ClusterEndpoint
	if clusterEndpointFromOptions != "" {
		return clusterEndpointFromOptions, nil // cluster endpoint is explicitly set
	}
	out, err := eksAPI.DescribeCluster(ctx, &eks.DescribeClusterInput{
		Name: aws.String(options.FromContext(ctx).ClusterName),
	})
	if err != nil {
		return "", fmt.Errorf("failed to resolve cluster endpoint, %w", err)
	}
	return *out.Cluster.Endpoint, nil
}

func GetCABundle(ctx context.Context, restConfig *rest.Config) (*string, error) {
	// Discover CA Bundle from the REST client. We could alternatively
	// have used the simpler client-go InClusterConfig() method.
	// However, that only works when Karpenter is running as a Pod
	// within the same cluster it's managing.
	if caBundle := options.FromContext(ctx).ClusterCABundle; caBundle != "" {
		return lo.ToPtr(caBundle), nil
	}
	transportConfig, err := restConfig.TransportConfig()
	if err != nil {
		return nil, fmt.Errorf("discovering caBundle, loading transport config, %w", err)
	}
	_, err = transport.TLSConfigFor(transportConfig) // fills in CAData!
	if err != nil {
		return nil, fmt.Errorf("discovering caBundle, loading TLS config, %w", err)
	}
	return lo.ToPtr(base64.StdEncoding.EncodeToString(transportConfig.TLS.CAData)), nil
}

func KubeDNSIP(ctx context.Context, kubernetesInterface kubernetes.Interface) (net.IP, error) {
	if kubernetesInterface == nil {
		return nil, fmt.Errorf("no K8s client provided")
	}
	dnsService, err := kubernetesInterface.CoreV1().Services("kube-system").Get(ctx, "kube-dns", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	kubeDNSIP := net.ParseIP(dnsService.Spec.ClusterIP)
	if kubeDNSIP == nil {
		return nil, fmt.Errorf("parsing cluster IP")
	}
	return kubeDNSIP, nil
}

func SetupIndexers(ctx context.Context, mgr manager.Manager) {
	lo.Must0(mgr.GetFieldIndexer().IndexField(ctx, &karpv1.NodeClaim{}, "status.instanceID", func(o client.Object) []string {
		if o.(*karpv1.NodeClaim).Status.ProviderID == "" {
			return nil
		}
		id, e := utils.ParseInstanceID(o.(*karpv1.NodeClaim).Status.ProviderID)
		if e != nil || id == "" {
			return nil
		}
		return []string{id}
	}), "failed to setup nodeclaim instanceID indexer")
	lo.Must0(mgr.GetFieldIndexer().IndexField(ctx, &corev1.Node{}, "spec.instanceID", func(o client.Object) []string {
		if o.(*corev1.Node).Spec.ProviderID == "" {
			return nil
		}
		id, e := utils.ParseInstanceID(o.(*corev1.Node).Spec.ProviderID)
		if e != nil || id == "" {
			return nil
		}
		return []string{id}
	}), "failed to setup node instanceID indexer")
}

func ValidateZonalShiftEnablement(ctx context.Context, eksAPI sdk.EKSAPI, arczonalshiftAPI sdk.ARCZonalShiftAPI) (string, error) {
	inputDC := eks.DescribeClusterInput{Name: &options.FromContext(ctx).ClusterName}
	outputDC, err := eksAPI.DescribeCluster(ctx, &inputDC)
	if err != nil {
		return "", fmt.Errorf("failed to describe cluster for zonal shift enablement, %w", err)
	}
	clusterArn := outputDC.Cluster.Arn
	inputGMR := arczonalshift.GetManagedResourceInput{ResourceIdentifier: clusterArn}
	_, getManagedResourceErr := arczonalshiftAPI.GetManagedResource(ctx, &inputGMR)
	if getManagedResourceErr != nil {
		// Resource is not found/registered in Zonal Shift. Throw an error.
		log.FromContext(ctx).WithValues("Cluster", clusterArn).V(1).Error(getManagedResourceErr, "Cluster not found in Zonal Shift")
		return "", fmt.Errorf("cluster not registered to Zonal Shift %w", getManagedResourceErr)
	}
	return *clusterArn, nil
}

func NewAWSSDKHTTPClient() *awshttp.BuildableClient {
	return awshttp.NewBuildableClient().
		WithTimeout(DefaultAWSSDKClientTimeout)
}
