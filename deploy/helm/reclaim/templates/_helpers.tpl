{{- define "reclaim.labels" -}}
app.kubernetes.io/name: reclaim
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}
{{- define "reclaim.selector" -}}
app.kubernetes.io/name: reclaim
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
