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
rules() { # rules <flags>: the rules of the ClusterRole are exactly stdin, so a right too many fails
	cat >"$t/want"
	render "$@" --show-only templates/rbac.yaml
	sed -n '/^rules:/,/^---/{/^---/!{/^$/!p;};}' "$t/out" >"$t/rules" # Helm 4 keeps blank lines that Helm 3 trims
	diff "$t/want" "$t/rules" >&2 || { echo "helm-check: ClusterRole rules differ: $*" >&2; exit 1; }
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
	# a variable of the user arrives in the container as a string, also beside those of the https front
	render $ok --set https.enabled=true --set 'extraEnv[0].name=WERBOT_GATEWAY_MAX_SESSIONS_PER_USER' --set-string 'extraEnv[0].value=0'
	grep -A1 '^            - name: WERBOT_GATEWAY_MAX_SESSIONS_PER_USER$' "$t/out" >"$t/env" || true
	grep -q '^              value: "0"$' "$t/env" || { echo "helm-check: extraEnv is not in the container" >&2; exit 1; }
	has '^            - name: WERBOT_GATEWAY_HTTPS_ADDR$'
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

	# default: no cluster mode, no https front, so an install without them renders as before
	render $ok --kube-version 1.36.0
	lacks '^kind: ServiceAccount$'; lacks '^kind: ClusterRole'; lacks 'serviceAccountName'
	lacks 'automountServiceAccountToken'; lacks 'WERBOT_GATEWAY_HTTP'; lacks 'containerPort'; lacks 'readinessProbe'
	# helm upgrade --reuse-values from a chart without these blocks leaves them absent: the same manifest
	cp "$t/out" "$t/default"
	render $ok --kube-version 1.36.0 --set kubernetes=null --set https=null --set service=null --set extraEnv=null
	cmp -s "$t/default" "$t/out" || { echo "helm-check: absent blocks change the manifest" >&2; exit 1; }

	# cluster mode: the pod runs as its own service account, bound to one ClusterRole
	k="$ok --set kubernetes.inCluster=true"
	$helm lint --strict "$chart" $k
	render $k --namespace team-a
	count '^kind: ServiceAccount$' 1; count '^kind: ClusterRole$' 1; count '^kind: ClusterRoleBinding$' 1
	has '^      serviceAccountName: "gw-werbot-gateway"$'; has '^      automountServiceAccountToken: true$'
	# the ClusterRole, its binding and the roleRef carry the namespace: two releases do not share one
	count '^  name: "team-a:gw-werbot-gateway"$' 3; has '^    namespace: "team-a"$'
	render $k --show-only templates/serviceaccount.yaml
	has '^  name: "gw-werbot-gateway"$'
	render $k --show-only templates/rbac.yaml
	has '^  kind: ClusterRole$'; has '^    name: "gw-werbot-gateway"$' # roleRef and subject

	# constrained impersonation from 1.36, legacy below; vendor suffixes of the version do not matter
	g="$k --set kubernetes.groups={devs,ops}"
	for v in 1.36.0 v1.36.4-eks-1234567 1.37.0; do
		render $k --kube-version $v
		has 'impersonate:user-info'; lacks '"impersonate"'
	done
	render $k --kube-version 1.35.9
	has '"impersonate"'; lacks 'impersonate:user-info'; lacks 'impersonate-on:'
	render $k --kube-version 1.35.9 --set kubernetes.rbac=constrained
	has 'impersonate:user-info'; lacks '"impersonate"'
	render $k --kube-version 1.36.0 --set kubernetes.rbac=legacy
	has '"impersonate"'; lacks 'impersonate:user-info'

	rules $g --kube-version 1.36.0 <<'EOF'
rules:
  - apiGroups: ["authentication.k8s.io"]
    resources: ["users", "uids", "userextras/werbot.io/session", "userextras/werbot.io/approval"]
    verbs: ["impersonate:user-info"]
  - apiGroups: ["authentication.k8s.io"]
    resources: ["groups"]
    resourceNames:
      - "devs"
      - "ops"
    verbs: ["impersonate:user-info"]
  - apiGroups: ["*"]
    resources: ["*"]
    verbs:
      - "impersonate-on:user-info:get"
      - "impersonate-on:user-info:list"
      - "impersonate-on:user-info:watch"
      - "impersonate-on:user-info:create"
      - "impersonate-on:user-info:update"
      - "impersonate-on:user-info:patch"
      - "impersonate-on:user-info:delete"
      - "impersonate-on:user-info:deletecollection"
  - nonResourceURLs: ["*"]
    verbs: ["impersonate-on:user-info:get"]
  - apiGroups: ["authorization.k8s.io"]
    resources: ["selfsubjectaccessreviews"]
    verbs: ["create"]
EOF
	rules $g --kube-version 1.35.0 <<'EOF'
rules:
  - apiGroups: [""]
    resources: ["users"]
    verbs: ["impersonate"]
  - apiGroups: [""]
    resources: ["groups"]
    resourceNames:
      - "devs"
      - "ops"
    verbs: ["impersonate"]
  - apiGroups: ["authentication.k8s.io"]
    resources: ["uids", "userextras/werbot.io/session", "userextras/werbot.io/approval"]
    verbs: ["impersonate"]
  - apiGroups: ["authorization.k8s.io"]
    resources: ["selfsubjectaccessreviews"]
    verbs: ["create"]
EOF
	# no groups listed: no rule for groups at all, since one without resourceNames would allow every group
	render $k --kube-version 1.36.0
	lacks '"groups"'; lacks 'resourceNames'
	render $k --kube-version 1.35.0
	lacks '"groups"'; lacks 'resourceNames'
	render $k --kube-version 1.36.0 --set 'kubernetes.impersonateVerbs={get,list}'
	count '^      - "impersonate-on:user-info:' 2
	refuses 'kubernetes.rbac must be auto, constrained or legacy' $k --set kubernetes.rbac=constraned
	refuses 'kubernetes.impersonateVerbs must be a non-empty list' $k --set kubernetes.impersonateVerbs=null
	refuses 'kubernetes.impersonateVerbs must be a non-empty list' $k --set kubernetes.impersonateVerbs=get
	refuses 'kubernetes.impersonateVerbs accepts only' $k --set 'kubernetes.impersonateVerbs={get,bind}'
	refuses 'kubernetes.impersonateVerbs accepts only' $k --set 'kubernetes.impersonateVerbs={*}'
	# a string is truthy in a template: "false" must not open anything
	refuses 'kubernetes.inCluster must be true or false' $ok --set-string kubernetes.inCluster=false
	refuses 'https.enabled must be true or false' $ok --set-string https.enabled=false
	refuses 'service.enabled must be true or false' $ok --set https.enabled=true --set-string service.enabled=false

	# https front: the listener, its port and the readiness probe; no Service and no rights in the cluster
	render $ok --set https.enabled=true
	has '- name: WERBOT_GATEWAY_HTTPS_ADDR$'; has 'value: ":8443"$'; has 'containerPort: 8443$'
	has '- name: WERBOT_GATEWAY_HTTP_ADDR$'; has 'value: ":9090"$'; has 'readinessProbe:'; has 'path: /readyz$'
	has '^              port: 9090$'
	lacks '^kind: Service$'; lacks '^kind: ClusterRole'
	render $ok --set https.enabled=true --set https.port=10443
	has 'value: ":10443"$'; has 'containerPort: 10443$'
	for p in 1024 65535; do
		render $ok --set https.enabled=true --set https.port=$p
		has "containerPort: $p\$"
	done
	for p in 1023 65536 8443.5 abc null; do
		refuses 'https.port must be an integer from 1024 to 65535' $ok --set https.enabled=true --set https.port=$p
	done
	for p in 2222 9090; do # the SSH listener and the one of the probe
		refuses "https.port $p is taken" $ok --set https.enabled=true --set https.port=$p
	done

	# Service: only when asked, port 443 to the front, the client address kept
	s="$ok --set https.enabled=true --set service.enabled=true"
	$helm lint --strict "$chart" $s
	render $s
	count '^kind: Service$' 1; has '^  type: "LoadBalancer"$'; has '^  externalTrafficPolicy: Local$'
	has '^      port: 443$'; has '^      targetPort: https$'; count 'instance: "gw"' 6
	# the selector holds no version label, or an upgrade would leave the Service without pods
	render $s --show-only templates/service.yaml
	count 'helm.sh/chart' 1
	render $s --set service.type=ClusterIP --set service.annotations.example=yes-please
	has '^  type: "ClusterIP"$'; lacks 'externalTrafficPolicy'; has '^    example: yes-please$'
	refuses 'service.enabled needs https.enabled' $ok --set service.enabled=true
	for v in null ExternalName; do # absent with --reuse-values, or a type that publishes nothing
		refuses 'service.type must be ClusterIP, NodePort or LoadBalancer' $s --set service.type=$v
	done
}
echo "helm-check: ok"
