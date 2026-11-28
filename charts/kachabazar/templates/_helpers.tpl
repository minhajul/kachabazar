{{/*
Chart label value: <name>-<version>, made label-safe.
*/}}
{{- define "kachabazar.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Helm's standard labels. They go on each object's metadata.labels only: never
on selectors (immutable, must stay as they were under Kustomize) and not on
pod templates (a chart version bump would otherwise restart every pod).
*/}}
{{- define "kachabazar.labels" -}}
helm.sh/chart: {{ include "kachabazar.chart" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Data of the kachabazar-config ConfigMap (configmap.yaml renders it).
*/}}
{{- define "kachabazar.configData" -}}
ERROR_RATE: {{ .Values.config.errorRate | quote }}
LATENCY_MS: {{ .Values.config.latencyMs | quote }}
LOG_LEVEL: {{ .Values.config.logLevel | quote }}
{{- end }}

{{/*
Pod annotation that rolls the Deployments whenever the ConfigMap's rendered
data changes; replaces Kustomize's ConfigMap hash suffix. Only the data is
hashed, so a chart version bump (helm.sh/chart label) does not restart pods.
*/}}
{{- define "kachabazar.configChecksum" -}}
checksum/config: {{ include "kachabazar.configData" . | sha256sum }}
{{- end }}
