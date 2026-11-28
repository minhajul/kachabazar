{{- define "logging.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "logging.jobLabels" -}}
app.kubernetes.io/component: setup-job
{{- end }}

{{- define "logging.image" -}}
{{ .repository }}:{{ .tag }}
{{- end }}

{{- define "logging.rustfsSecretName" -}}
{{ .Values.credentials.rustfs.existingSecret | default "rustfs-credentials" }}
{{- end }}

{{- define "logging.openobserveSecretName" -}}
{{ .Values.credentials.openobserve.existingSecret | default "openobserve-root" }}
{{- end }}

{{- define "logging.s3Endpoint" -}}
http://rustfs.{{ .Release.Namespace }}.svc.{{ .Values.clusterDomain }}:9000
{{- end }}

{{- define "logging.s3ClientData" -}}
BUCKET: {{ .Values.s3.bucket | quote }}
S3_ENDPOINT_URL: {{ include "logging.s3Endpoint" . | quote }}
AWS_REGION: {{ .Values.s3.region | quote }}
{{- end }}

{{- define "logging.collectorConfig" -}}
{{ tpl (.Files.Get "files/collector.yaml") . }}
{{- end }}

{{- define "logging.consumerConfig" -}}
{{ tpl (.Files.Get "files/consumer.yaml") . }}
{{- end }}
