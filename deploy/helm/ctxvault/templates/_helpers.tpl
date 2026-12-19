{{- define "ctxvault.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "ctxvault.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "ctxvault.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "ctxvault.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "ctxvault.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "ctxvault.authSecret" -}}
{{- default (printf "%s-auth" (include "ctxvault.fullname" .)) .Values.auth.existingSecret -}}
{{- end -}}

{{- define "ctxvault.dsnSecret" -}}
{{- default (printf "%s-dsn" (include "ctxvault.fullname" .)) .Values.mapping.existingSecret -}}
{{- end -}}

{{- define "ctxvault.useDSN" -}}
{{- if or .Values.mapping.existingSecret .Values.mapping.dsn -}}true{{- end -}}
{{- end -}}
