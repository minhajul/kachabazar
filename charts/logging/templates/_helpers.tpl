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

{{- define "logging.svcHost" -}}
{{ index . 1 }}.{{ (index . 0).Release.Namespace }}.svc.{{ (index . 0).Values.clusterDomain }}
{{- end }}

{{- define "logging.versionLabel" -}}
app.kubernetes.io/version: {{ .tag | quote }}
{{- end }}

{{- define "logging.s3Endpoint" -}}
http://{{ include "logging.svcHost" (list . "rustfs") }}:9000
{{- end }}

{{- define "logging.s3ClientData" -}}
BUCKET: {{ .Values.s3.bucket | quote }}
S3_ENDPOINT_URL: {{ include "logging.s3Endpoint" . | quote }}
AWS_REGION: {{ .Values.s3.region | quote }}
{{- end }}

{{- define "logging.s3ClientEnv" -}}
envFrom:
  - configMapRef:
      name: s3-client
env:
  - name: AWS_ACCESS_KEY_ID
    valueFrom:
      secretKeyRef: {name: {{ include "logging.rustfsSecretName" . }}, key: access-key}
  - name: AWS_SECRET_ACCESS_KEY
    valueFrom:
      secretKeyRef: {name: {{ include "logging.rustfsSecretName" . }}, key: secret-key}
{{- end }}

{{- define "logging.collectorConfig" -}}
{{ tpl (.Files.Get "files/collector.yaml") . }}
{{- end }}

{{- define "logging.consumerConfig" -}}
{{ tpl (.Files.Get "files/consumer.yaml") . }}
{{- end }}

{{- define "logging.o2Dashboard" -}}
{{- $d := tpl (.Files.Get "files/openobserve/dashboard.yaml") . | fromYaml -}}
{{- $stream := .Values.pipeline.appStream -}}
{{- $panels := list -}}
{{- range $i, $p := $d.panels -}}
{{- $x := list (dict "label" " " "alias" "x_axis_1" "column" "x_axis_1" "color" nil "aggregationFunction" "histogram" "sortBy" "ASC" "args" (list (dict "value" nil))) -}}
{{- $y := list (dict "label" $p.yLabel "alias" "y_axis_1" "column" "y_axis_1" "color" nil "aggregationFunction" "count") -}}
{{- $breakdown := list -}}
{{- with $p.breakdown }}{{ $breakdown = list (dict "label" . "alias" "breakdown_1" "column" "breakdown_1" "color" nil) }}{{ end -}}
{{- $filter := dict "filterType" "group" "logicalOperator" "AND" "conditions" (list) -}}
{{- $fields := dict "stream" $stream "stream_type" "logs" "x" $x "y" $y "z" (list) "breakdown" $breakdown "filter" $filter -}}
{{- $query := dict "query" $p.sql "vrlFunctionQuery" "" "customQuery" true "fields" $fields "config" (dict "promql_legend" "") -}}
{{- $config := dict "show_legends" true "legends_position" "bottom" "unit" ($p.unit | default "default") "decimals" 2 "drilldown" (list) -}}
{{- $layout := dict "x" (mul 24 (mod $i 2)) "y" (mul 9 (div $i 2)) "w" 24 "h" 9 "i" (add1 $i) -}}
{{- $panels = append $panels (dict "id" (printf "panel_%d" (add1 $i)) "type" $p.type "title" $p.title "description" "" "config" $config "queryType" "sql" "queries" (list $query) "layout" $layout) -}}
{{- end -}}
{{- $range := dict "type" "relative" "relativeTimePeriod" "30m" "startTime" 0 "endTime" 0 -}}
{{- $tabs := list (dict "tabId" "default" "name" "Default" "panels" $panels) -}}
{{- toPrettyJson (dict "version" 8 "title" $d.title "description" $d.description "variables" (dict "list" (list) "showDynamicFilters" true) "defaultDatetimeDuration" $range "tabs" $tabs) -}}
{{- end }}
