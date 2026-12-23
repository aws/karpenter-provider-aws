#!/usr/bin/env bash
# Renders the chart the way `helm upgrade --reuse-values` does, with the values of the last released chart, and fails
# when the controller would get a feature gate that isn't true or false, or an env var that's empty only because the
# old values lack a key this chart added. Both make the controller exit on startup.
set -eu -o pipefail

chart=charts/karpenter
version=$(yq '.version' "${chart}/Chart.yaml")
tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT

cp -rL "${chart}" "${tmp}/current"
cp -rL "${chart}" "${tmp}/reuse"
if ! helm show values oci://public.ecr.aws/karpenter/karpenter --version "${version}" >"${tmp}/reuse/values.yaml"; then
  echo "can't fetch the values of released chart ${version}"
  [ "${CI:-}" = true ] && exit 1
  exit 0
fi

render_env() {
  helm template karpenter "${tmp}/$1" --set settings.clusterName=verify |
    yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[].env[] | select(has("value")) | .name + "=" + .value'
}
render_env current >"${tmp}/current.env"
render_env reuse >"${tmp}/reuse.env"

failed=0
for case in current reuse; do
  bad=$(grep -E '^(AWS_)?FEATURE_GATES=' "${tmp}/${case}.env" | cut -d= -f2- | tr ',' '\n' | grep -Ev '^[A-Za-z0-9]+=(true|false)$' || true)
  if [ -n "${bad}" ]; then
    failed=1
    echo "Feature gates rendered with the ${case} values aren't true or false:"
    echo "${bad}" | sed 's/^/  /'
  fi
done

empty=$(grep -E '^[A-Z0-9_]+=$' "${tmp}/reuse.env" | cut -d= -f1 | while read -r name; do
  grep -Eq "^${name}=.+" "${tmp}/current.env" && echo "${name}"
done || true)
if [ -n "${empty}" ]; then
  failed=1
  echo "These env vars render empty with the values of released chart ${version}, but not with ${chart}/values.yaml:"
  echo "${empty}" | sed 's/^/  /'
fi

if [ "${failed}" = 1 ]; then
  echo "helm upgrade --reuse-values keeps the old values, so a key added since ${version} is unset."
  echo "Give it a default in ${chart}/templates/deployment.yaml, e.g. '{{ .Values.settings.featureGates.newGate | default false }}'."
fi
exit "${failed}"
