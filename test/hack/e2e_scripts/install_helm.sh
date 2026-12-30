TEMPDIR=$(mktemp -d)
ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
curl -fsSL --retry 5 --retry-all-errors -o "${TEMPDIR}/helm.tar.gz" "https://get.helm.sh/helm-${HELM_VERSION}-linux-${ARCH}.tar.gz"
tar -xzf "${TEMPDIR}/helm.tar.gz" -C "${TEMPDIR}"
sudo install "${TEMPDIR}/linux-${ARCH}/helm" /usr/local/bin/helm
