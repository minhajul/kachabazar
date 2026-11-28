{{/*
Helm's standard labels. They go on metadata.labels only, never into selectors
(selectors are immutable and stay exactly as they were under Kustomize) and not on
pod templates (a chart version bump would otherwise restart every pod).
*/}}
{{- define "logging.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Stable label on the one-off setup Jobs (whose names carry the release revision), so
callers can wait for them without knowing the revision:
  kubectl -n <ns> wait --for=condition=complete job -l app.kubernetes.io/component=setup-job
*/}}
{{- define "logging.jobLabels" -}}
app.kubernetes.io/component: setup-job
{{- end }}

{{/*
Image reference from an images.<name> entry: {{ include "logging.image" .Values.images.kafka }}
*/}}
{{- define "logging.image" -}}
{{ .repository }}:{{ .tag }}
{{- end }}

{{/* Secret names: the chart's own Secret, or credentials.<x>.existingSecret when set. */}}
{{- define "logging.rustfsSecretName" -}}
{{ .Values.credentials.rustfs.existingSecret | default "rustfs-credentials" }}
{{- end }}

{{- define "logging.openobserveSecretName" -}}
{{ .Values.credentials.openobserve.existingSecret | default "openobserve-root" }}
{{- end }}

{{/* In-cluster S3 endpoint: the rustfs Service. */}}
{{- define "logging.s3Endpoint" -}}
http://rustfs.{{ .Release.Namespace }}.svc.cluster.local:9000
{{- end }}

{{/*
Data of the s3-client ConfigMap. Shared by the ConfigMap and the checksum/config
annotation of the pods that load it, so a change rolls them.
*/}}
{{- define "logging.s3ClientData" -}}
BUCKET: {{ .Values.s3.bucket | quote }}
S3_ENDPOINT_URL: {{ include "logging.s3Endpoint" . | quote }}
AWS_REGION: {{ .Values.s3.region | quote }}
{{- end }}

{{/*
Fluent Bit configs from files/. They go through `tpl` only so they can use
{{ .Release.Namespace }} in service DNS names; everything else in them, including
Fluent Bit's own ${VAR} and $TAG syntax, is passed through unchanged. Shared by the
ConfigMaps and the checksum/config annotations.
*/}}
{{- define "logging.collectorConfig" -}}
{{ tpl (.Files.Get "files/collector.yaml") . }}
{{- end }}

{{- define "logging.consumerConfig" -}}
{{ tpl (.Files.Get "files/consumer.yaml") . }}
{{- end }}
