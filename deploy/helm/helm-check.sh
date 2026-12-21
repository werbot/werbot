#!/bin/sh
# Chart checks (make helm-check): lint, the manifest of a valid install and every refusal of the values,
# each refusal by its text and after a render that passes. Usage: HELM=helm sh helm-check.sh <chart dir>
# This file sits next to the chart, not in it, so `helm package` leaves it out.
set -eu
chart=${1:?usage: helm-check.sh <chart dir>}
helm=${HELM:-helm}
url='--set serverURL=https://werbot.example.com'
ok="$url --set joinToken=tok"
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT

# shellcheck disable=SC2086 # $helm may be a command with arguments, $ok a list of flags
tpl() { $helm template gw "$chart" "$@" >"$t/out" 2>"$t/err"; }
render() { tpl "$@" || { echo "helm-check: render failed: $*" >&2; cat "$t/err" >&2; exit 1; }; }
has() { grep -Eq -- "$1" "$t/out" || { echo "helm-check: manifest lacks: $1" >&2; exit 1; }; }
lacks() { ! grep -Eq -- "$1" "$t/out" || { echo "helm-check: manifest has: $1" >&2; exit 1; }; }
count() { # count <pattern> <want>: lines of the manifest that match
	n=$(grep -Ec -- "$1" "$t/out" || true)
	[ "$n" = "$2" ] || { echo "helm-check: want $2 of: $1, got $n" >&2; exit 1; }
}
refuses() {
	msg=$1; shift
	if tpl "$@"; then echo "helm-check: accepted, want error: $msg" >&2; exit 1; fi
	grep -Fq -- "$msg" "$t/err" || { echo "helm-check: error lacks: $msg" >&2; cat "$t/err" >&2; exit 1; }
}

# shellcheck disable=SC2086
{
	$helm lint --strict "$chart" $ok
	$helm lint --strict "$chart" $url --set existingSecret=my-secret

	render $ok
	has '^kind: StatefulSet$'; has '^kind: Secret$'; lacks '^kind: Service$'
	# pod: non-root, volume owned by the group, no seccomp or capability surprises
	has 'runAsNonRoot: true'; has 'runAsUser: 65532'; has 'fsGroup: 65532'
	has 'fsGroupChangePolicy: OnRootMismatch'; has 'type: RuntimeDefault'
	has 'readOnlyRootFilesystem: true'; has 'allowPrivilegeEscalation: false'; has 'drop: \["ALL"\]'
	has 'terminationGracePeriodSeconds: 60'
	# container: image, arguments, environment and the token from the Secret
	has 'args: \["gateway"\]'; has 'image: "ghcr.io/werbot/werbot:v[0-9]'
	has 'value: "https://werbot.example.com"'; has 'value: /var/lib/werbot/gateway'
	has '- name: WERBOT_GATEWAY_JOIN_TOKEN$'; has 'key: WERBOT_GATEWAY_JOIN_TOKEN$'; has 'optional: true'
	has 'WERBOT_GATEWAY_JOIN_TOKEN: "tok"'
	# volume: the mount and the claim share the name, the data directory lies inside the mount
	has 'mountPath: /var/lib/werbot$'; has '- name: data$'; has '^ +name: data$'; has 'storage: "2Gi"'
	has 'app.kubernetes.io/instance: "gw"'

	render $ok --set image.repository=ghcr.io/werbot/werbot-ee --set image.tag=v1.2.0
	has 'image: "ghcr.io/werbot/werbot-ee:v1.2.0"'
	render $ok --set replicas=3 --set persistence.size=5Gi --set resources.limits.memory=256Mi
	has 'replicas: 3'; has 'storage: "5Gi"'; has 'memory: 256Mi'
	render $url --set existingSecret=my-secret
	lacks '^kind: Secret$'; has '^kind: StatefulSet$'; has 'name: "my-secret"$'
	render $url --set existingSecret=123 # a number must still be a string
	has 'name: "123"$'

	# the Secret and the name the pod reads are the same, and the pod template carries the selector labels
	render $ok --show-only templates/secret.yaml
	has '^  name: gw-werbot-gateway$'
	render $ok --show-only templates/statefulset.yaml
	has 'name: "gw-werbot-gateway"$'; count 'instance: "gw"' 3

	refuses 'serverURL is required' --set joinToken=tok
	refuses 'set only one of joinToken and existingSecret' $ok --set existingSecret=my-secret
	refuses 'joinToken or existingSecret is required' $url
}
echo "helm-check: ok"
