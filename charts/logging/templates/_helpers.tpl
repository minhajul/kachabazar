{{/*
Helm's standard labels. They go on metadata.labels only, never into selectors
(selectors are immutable and stay exactly as they were under Kustomize).
*/}}
{{- define "logging.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
