{{/*
Common labels
*/}}
{{- define "overlay-nri.labels" -}}
app.kubernetes.io/name: overlay-nri
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "overlay-nri.selectorLabels" -}}
app.kubernetes.io/name: overlay-nri
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
ServiceAccount name when created or explicitly configured
*/}}
{{- define "overlay-nri.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default .Release.Name .Values.serviceAccount.name }}
{{- else }}
{{- .Values.serviceAccount.name }}
{{- end }}
{{- end }}
