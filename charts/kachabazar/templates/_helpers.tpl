{{- define "kachabazar.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "kachabazar.labels" -}}
helm.sh/chart: {{ include "kachabazar.chart" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Values.image.tag | default .Chart.AppVersion | quote }}
{{- end }}

{{- define "kachabazar.configData" -}}
ERROR_RATE: {{ .Values.config.errorRate | quote }}
LATENCY_MS: {{ .Values.config.latencyMs | quote }}
LOG_LEVEL: {{ .Values.config.logLevel | quote }}
{{- end }}

{{- define "kachabazar.configChecksum" -}}
checksum/config: {{ include "kachabazar.configData" . | sha256sum }}
{{- end }}

{{- define "kachabazar.selectorLabels" -}}
app.kubernetes.io/name: kachabazar
app.kubernetes.io/component: {{ . }}
{{- end }}
