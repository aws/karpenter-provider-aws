aws eks update-kubeconfig --name "$CLUSTER_NAME"

CHART="oci://$ECR_ACCOUNT_ID.dkr.ecr.$ECR_REGION.amazonaws.com/karpenter/snapshot/karpenter"
VERSION="0-$(git rev-parse HEAD)"
GIT_REF="$(git rev-parse HEAD)"
# A release (vX.Y.Z) installs the published chart, since snapshots expire from the snapshot ECR repo
if [ -n "${KARPENTER_RELEASE_VERSION:-}" ]; then
  CHART="oci://public.ecr.aws/karpenter/karpenter"
  VERSION="${KARPENTER_RELEASE_VERSION#v}"
  GIT_REF="$KARPENTER_RELEASE_VERSION"
fi
ADDITIONAL_FLAGS=""
if [[ "$PRIVATE_CLUSTER" == "true" ]]; then
  CHART="oci://$ACCOUNT_ID.dkr.ecr.$REGION.amazonaws.com/karpenter/snapshot/karpenter"
  ADDITIONAL_FLAGS="--set .Values.controller.image.repository=$ACCOUNT_ID.dkr.ecr.$REGION.amazonaws.com/karpenter/snapshot/controller --set .Values.controller.image.digest=\"\" --set .Values.postInstallHook.image.repository=$ACCOUNT_ID.dkr.ecr.$REGION.amazonaws.com/ecr-public/bitnami/kubectl --set .Values.postInstallHook.image.digest=\"\""
fi

# DRA needs resource.k8s.io/v1 (GA in 1.34), and either DRA gate forces ignoreDRARequests off, so drop all three before 1.34
DRA_FLAGS="--set settings.awsFeatureGates.draNVIDIAGPU=true --set settings.awsFeatureGates.draEFA=true --set settings.ignoreDRARequests=false"
# [ ] rather than [[ ]], since the private cluster CodeBuild buildspec runs this script under /bin/sh
K8S_MINOR="${K8S_VERSION#*.}"
K8S_MINOR="${K8S_MINOR%%.*}"
if [ -n "${K8S_VERSION:-}" ] && [ "${K8S_VERSION%%.*}" = "1" ] && [ "$K8S_MINOR" -lt 34 ]; then
  DRA_FLAGS=""
fi

helm upgrade --install karpenter "${CHART}" \
  -n kube-system \
  --version "$VERSION" \
  --set logLevel=debug \
  --set settings.isolatedVPC=${PRIVATE_CLUSTER} \
  --set serviceAccount.annotations."eks\.amazonaws\.com/role-arn"="arn:aws:iam::$ACCOUNT_ID:role/karpenter-irsa-$CLUSTER_NAME" \
  $ADDITIONAL_FLAGS \
  --set settings.clusterName="$CLUSTER_NAME" \
  --set settings.interruptionQueue="$CLUSTER_NAME" \
  --set settings.enableZonalShift=true \
  --set settings.featureGates.spotToSpotConsolidation=true \
  --set settings.featureGates.nodeRepair=true \
  --set settings.featureGates.reservedCapacity=true \
  --set settings.featureGates.nodeOverlay=true \
  --set settings.featureGates.staticCapacity=true \
  --set settings.featureGates.capacityBuffer=true \
  --set settings.featureGates.predictionEnabled=true \
  --set settings.awsFeatureGates.nodeClassCEL=true \
  --set settings.awsFeatureGates.rebootForRepair=true \
  --set settings.featureGates.inPlaceDrift=true \
  --set settings.awsFeatureGates.replaceRootVolume=true \
  $DRA_FLAGS \
  --set "controller.env[0].name=KUBE_CACHE_MUTATION_DETECTOR" \
  --set-string "controller.env[0].value=${CACHE_MUTATION_DETECTOR:-true}" \
  --set controller.resources.requests.cpu=5 \
  --set controller.resources.requests.memory=3Gi \
  --set controller.resources.limits.cpu=5 \
  --set controller.resources.limits.memory=3Gi \
  --set serviceMonitor.enabled=true \
  --set serviceMonitor.additionalLabels.scrape=enabled \
  --set "serviceMonitor.endpointConfig.relabelings[0].targetLabel=clusterName" \
  --set "serviceMonitor.endpointConfig.relabelings[0].replacement=$CLUSTER_NAME" \
  --set "serviceMonitor.endpointConfig.relabelings[1].targetLabel=gitRef" \
  --set "serviceMonitor.endpointConfig.relabelings[1].replacement=$GIT_REF" \
  --set "serviceMonitor.endpointConfig.relabelings[2].targetLabel=mostRecentTag" \
  --set "serviceMonitor.endpointConfig.relabelings[2].replacement=$(git describe --abbrev=0 --tags)" \
  --set "serviceMonitor.endpointConfig.relabelings[3].targetLabel=commitsAfterTag" \
  --set "serviceMonitor.endpointConfig.relabelings[3].replacement=\"$(git describe --tags | cut -d '-' -f 2)\"" \
  --wait
