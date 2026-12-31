#!/bin/sh
# make e2e-kind: a throwaway kind cluster and the pinned tools, then the kind
# tests of internal/app. Linux on amd64 only (a server or CI). The Makefile
# gives KIND_VERSION, KIND_SHA256, KIND_NODE, KUBECTL_VERSIONS (version:sha256),
# HELM_E2E_VERSION and HELM_E2E_SHA256.
# The cluster KIND_CLUSTER (werbot-k4) is made when it is not there and stays,
# for make redteam-kube and the next run: kind delete cluster -n <cluster>
# removes it. Its kubeconfig is $KIND_CACHE/<cluster>.kubeconfig, never a
# default one.
set -eu
trap 'echo "rc=$?"' EXIT # the last line of a log, also of a failure before the tests
cd "$(dirname "$0")" # kind reads audit-policy.yaml from here
root=$(cd ../../.. && pwd)
cache=${KIND_CACHE:-$root/.cache/kind}
cluster=${KIND_CLUSTER:-werbot-k4}
kubeconfig=$cache/$cluster.kubeconfig
[ "$(uname -s)-$(uname -m)" = Linux-x86_64 ] || { echo 'e2e-kind: linux/amd64 only' >&2; exit 1; }
mkdir -p "$cache/bin" "$cache/home"
echo "e2e-kind: commit $(git -C "$root" rev-parse HEAD 2>/dev/null || echo unknown), node $KIND_NODE, GOFLAGS=${GOFLAGS:-}"

fetch() { # fetch <url> <sha256> <file>: an executable file with that sum
	if ! { [ -f "$3" ] && echo "$2  $3" | sha256sum -c --status; }; then
		mkdir -p "$(dirname "$3")"
		curl -fsSL -o "$3" "$1"
		echo "$2  $3" | sha256sum -c --status || { echo "e2e-kind: wrong checksum of $1" >&2; exit 1; }
	fi
	chmod +x "$3"
}
fetch "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-amd64" "$KIND_SHA256" "$cache/bin/kind"
for v in $KUBECTL_VERSIONS; do
	fetch "https://dl.k8s.io/release/v${v%:*}/bin/linux/amd64/kubectl" "${v#*:}" "$cache/kubectl/${v%:*}/kubectl"
done
fetch "https://get.helm.sh/helm-$HELM_E2E_VERSION-linux-amd64.tar.gz" "$HELM_E2E_SHA256" "$cache/helm.tar.gz"
tar -xzf "$cache/helm.tar.gz" -C "$cache/bin" --strip-components=1 linux-amd64/helm

kind() { HOME=$cache/home "$cache/bin/kind" "$@"; }
if kind get clusters | grep -qx "$cluster"; then
	image=$(docker inspect --format '{{.Config.Image}}' "$cluster-control-plane")
	[ "$image" = "$KIND_NODE" ] || { echo "e2e-kind: cluster $cluster runs $image, not KIND_NODE" >&2; exit 1; }
	kind export kubeconfig -n "$cluster" --kubeconfig "$kubeconfig"
else
	sh "$root/scripts/pull.sh" "$KIND_NODE"
	kind create cluster -n "$cluster" --config cluster.yaml --image "$KIND_NODE" --kubeconfig "$kubeconfig" --wait 5m
fi

cd "$root"
GOCACHE=$(go env GOCACHE) GOPATH=$(go env GOPATH) GOMODCACHE=$(go env GOMODCACHE)
export GOCACHE GOPATH GOMODCACHE
HOME=$cache/home PATH=$cache/bin:$PATH WERBOT_TEST_KIND=$kubeconfig WERBOT_TEST_KUBECTL=$cache/kubectl \
	go test -count=1 -timeout 60m -v -run "${KIND_TESTS:-^TestKubeE2E}" ./internal/app/
