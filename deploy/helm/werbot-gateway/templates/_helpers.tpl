{{/* Resource name: the release name, with the chart name added when the release does not carry it. */}}
{{- define "werbot-gateway.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 52 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 52 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "werbot-gateway.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{- define "werbot-gateway.labels" -}}
{{ include "werbot-gateway.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | quote }}
{{- end -}}

{{/* Secret that holds the join token: the one of the chart or the one of the user. */}}
{{- define "werbot-gateway.secretName" -}}
{{- default (include "werbot-gateway.fullname" .) .Values.existingSecret -}}
{{- end -}}

{{/* Refuses values that cannot work, with a text that names the value. */}}
{{- define "werbot-gateway.validate" -}}
{{- $_ := required "serverURL is required: set it to the URL of the Werbot server" .Values.serverURL -}}
{{- if and .Values.joinToken .Values.existingSecret -}}
{{- fail "set only one of joinToken and existingSecret, not both" -}}
{{- end -}}
{{- if not (or .Values.joinToken .Values.existingSecret) -}}
{{- fail "joinToken or existingSecret is required: set the pool join token or the name of a Secret that holds it" -}}
{{- end -}}
{{- include "werbot-gateway.validateModes" . -}}
{{- end -}}

{{/* The values of the https front, its Service and the cluster mode. Absent blocks (an upgrade with
     --reuse-values from a chart without them) mean off. */}}
{{- define "werbot-gateway.validateModes" -}}
{{- /* a string is truthy, so "false" would turn a switch on */}}
{{- range $name, $v := dict "kubernetes.inCluster" (.Values.kubernetes).inCluster "https.enabled" (.Values.https).enabled "service.enabled" (.Values.service).enabled -}}
{{- if not (or (kindIs "invalid" $v) (kindIs "bool" $v)) -}}
{{- fail (printf "%s must be true or false, without quotes" $name) -}}
{{- end -}}
{{- end -}}
{{- if and (.Values.service).enabled (not (.Values.https).enabled) -}}
{{- fail "service.enabled needs https.enabled: the Service publishes the https front" -}}
{{- end -}}
{{- if and (.Values.service).enabled (not (has .Values.service.type (list "ClusterIP" "NodePort" "LoadBalancer"))) -}}
{{- fail "service.type must be ClusterIP, NodePort or LoadBalancer" -}}
{{- end -}}
{{- if (.Values.https).enabled -}}
{{- $port := .Values.https.port -}}
{{- $n := int $port -}}
{{- if or (kindIs "string" $port) (ne (toString $port) (toString $n)) (lt $n 1024) (gt $n 65535) -}}
{{- fail "https.port must be an integer from 1024 to 65535" -}}
{{- end -}}
{{- /* the SSH listener (the default of the gateway) and the one of /readyz (statefulset.yaml) */}}
{{- if or (eq $n 2222) (eq $n 9090) -}}
{{- fail (printf "https.port %d is taken: the gateway listens on 2222 for SSH and on 9090 for /readyz and /metrics" $n) -}}
{{- end -}}
{{- end -}}
{{- if (.Values.kubernetes).inCluster -}}
{{- if not (has .Values.kubernetes.rbac (list "auto" "constrained" "legacy")) -}}
{{- fail "kubernetes.rbac must be auto, constrained or legacy" -}}
{{- end -}}
{{- $verbs := .Values.kubernetes.impersonateVerbs -}}
{{- if not (and $verbs (kindIs "slice" $verbs)) -}}
{{- fail "kubernetes.impersonateVerbs must be a non-empty list" -}}
{{- end -}}
{{- range $verbs -}}
{{- /* a closed list: the entries become verbs of the ClusterRole, and RBAC reads no wildcard inside one */}}
{{- if not (has . (list "get" "list" "watch" "create" "update" "patch" "delete" "deletecollection")) -}}
{{- fail (printf "kubernetes.impersonateVerbs accepts only get, list, watch, create, update, patch, delete and deletecollection, not %q" (toString .)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* "true" for constrained impersonation, empty for the legacy verb. */}}
{{- define "werbot-gateway.constrainedRBAC" -}}
{{- if or (eq .Values.kubernetes.rbac "constrained") (and (eq .Values.kubernetes.rbac "auto") (semverCompare ">=1.36-0" .Capabilities.KubeVersion.Version)) -}}
true
{{- end -}}
{{- end -}}
