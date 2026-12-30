CHART="oci://$ECR_ACCOUNT_ID.dkr.ecr.$ECR_REGION.amazonaws.com/karpenter/snapshot/karpenter"
VERSION="0-$(git rev-parse HEAD)"
if [ -n "${KARPENTER_RELEASE_VERSION:-}" ]; then
  CHART="oci://public.ecr.aws/karpenter/karpenter"
  VERSION="${KARPENTER_RELEASE_VERSION#v}"
fi
if [[ "$PRIVATE_CLUSTER" == "true" ]]; then
  CHART="oci://$ACCOUNT_ID.dkr.ecr.$REGION.amazonaws.com/karpenter/snapshot/karpenter"
fi

helm diff upgrade --namespace kube-system \
karpenter "${CHART}" \
--version "$VERSION" \
--reuse-values --three-way-merge --detailed-exitcode --no-hooks
