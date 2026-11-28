{{/*
Expand the name of the chart.
*/}}
{{- define "archie.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "archie.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "archie.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "archie.labels" -}}
helm.sh/chart: {{ include "archie.chart" . }}
{{ include "archie.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "archie.selectorLabels" -}}
app.kubernetes.io/name: {{ include "archie.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
ServiceAccount name.
*/}}
{{- define "archie.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "archie.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Container image reference, preferring digest pinning when configured.
*/}}
{{- define "archie.image" -}}
{{- if .Values.image.digest }}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest }}
{{- else }}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}
{{- end }}

{{/*
Migration secret name.
*/}}
{{- define "archie.migrateSecretName" -}}
{{- default .Values.secrets.existingSecret .Values.migrate.existingSecret }}
{{- end }}

{{/*
Render a map to YAML while omitting keys whose value is null (used so OpenShift
restricted-v2 overlays can unset runAsUser, runAsGroup, and fsGroup cleanly).
*/}}
{{- define "archie.compactYaml" -}}
{{- $out := dict -}}
{{- range $k, $v := . -}}
{{- if not (kindIs "invalid" $v) -}}
{{- if kindIs "map" $v -}}
{{- $sub := include "archie.compactYaml" $v -}}
{{- if $sub -}}
{{- $_ := set $out $k (fromYaml $sub) -}}
{{- end -}}
{{- else -}}
{{- $_ := set $out $k $v -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $out -}}
{{- toYaml $out -}}
{{- end -}}
{{- end }}

{{/*
Dashboard name and selector labels. The name differs from the API's, so the
API's Service and NetworkPolicy never select dashboard pods.
*/}}
{{- define "archie.frontendFullname" -}}
{{- printf "%s-frontend" (include "archie.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "archie.frontendSelectorLabels" -}}
app.kubernetes.io/name: {{ printf "%s-frontend" (include "archie.name" .) | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "archie.frontendLabels" -}}
helm.sh/chart: {{ include "archie.chart" . }}
{{ include "archie.frontendSelectorLabels" . }}
app.kubernetes.io/component: frontend
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "archie.frontendImage" -}}
{{- if .Values.frontend.image.digest }}
{{- printf "%s@%s" .Values.frontend.image.repository .Values.frontend.image.digest }}
{{- else }}
{{- printf "%s:%s" .Values.frontend.image.repository .Values.frontend.image.tag }}
{{- end }}
{{- end }}

{{/*
OpenShell sandbox gateway name, selector labels, ServiceAccount, and image.
Uses its own selector labels so archie's Service and NetworkPolicy never select
gateway pods.
*/}}
{{- define "archie.openshellFullname" -}}
{{- printf "%s-openshell-gateway" (include "archie.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "archie.openshellSelectorLabels" -}}
app.kubernetes.io/name: {{ printf "%s-openshell-gateway" (include "archie.name" .) | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "archie.openshellLabels" -}}
helm.sh/chart: {{ include "archie.chart" . }}
{{ include "archie.openshellSelectorLabels" . }}
app.kubernetes.io/component: openshell-gateway
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "archie.openshellServiceAccountName" -}}
{{- if .Values.openshellGateway.serviceAccount.create }}
{{- default (include "archie.openshellFullname" .) .Values.openshellGateway.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.openshellGateway.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "archie.openshellImage" -}}
{{- if .Values.openshellGateway.image.digest }}
{{- printf "%s@%s" .Values.openshellGateway.image.repository .Values.openshellGateway.image.digest }}
{{- else }}
{{- printf "%s:%s" .Values.openshellGateway.image.repository .Values.openshellGateway.image.tag }}
{{- end }}
{{- end }}
