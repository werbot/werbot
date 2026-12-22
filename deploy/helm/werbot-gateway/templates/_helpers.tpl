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
{{- end -}}
