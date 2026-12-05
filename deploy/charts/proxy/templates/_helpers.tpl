{{/* Expand the chart name. */}}
{{- define "proxy.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Create a release-specific, DNS-safe resource name. */}}
{{- define "proxy.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := include "proxy.name" . }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "proxy.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "proxy.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "proxy.selectorLabels" -}}
app.kubernetes.io/name: {{ include "proxy.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "proxy.configMapName" -}}
{{- default (include "proxy.fullname" .) .Values.config.existingConfigMap }}
{{- end }}

{{- define "proxy.claimName" -}}
{{- default (include "proxy.fullname" .) .Values.persistence.existingClaim }}
{{- end }}

{{- define "proxy.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}
{{- end }}

{{/*
The name is always rendered, "default" included. Leaving the field out doesn't
take a pod back to the default account: an upgrade that drops
serviceAccountName keeps the old name in the deprecated serviceAccount field.
*/}}
{{- define "proxy.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "proxy.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end }}

{{/*
The port the container listens on: service.containerPort when set, else the
port of config.data.listen in the generated configuration, else 8080.
*/}}
{{- define "proxy.containerPort" -}}
{{- $data := .Values.config.data | default dict -}}
{{- $listen := get $data "listen" | default "" | toString -}}
{{- if .Values.service.containerPort -}}
{{- int .Values.service.containerPort -}}
{{- else if and (not .Values.config.existingConfigMap) (regexMatch ":[0-9]+$" $listen) -}}
{{- regexFind "[1-9][0-9]*$" $listen | int -}}
{{- else -}}
8080
{{- end -}}
{{- end }}

{{/*
proxy.sqliteForCertain is "true" when the generated configuration uses SQLite
and nothing outside it can set the database.
*/}}
{{- define "proxy.sqliteForCertain" -}}
{{- $data := .Values.config.data | default dict -}}
{{- $database := get $data "database" | default dict -}}
{{- $driver := get $database "driver" | default "sqlite" | toString | lower -}}
{{- $fromEnv := false -}}
{{- range .Values.extraEnv -}}
{{- if hasPrefix "PROXY_DATABASE_" (toString .name) -}}
{{- $fromEnv = true -}}
{{- end -}}
{{- end -}}
{{- if and (eq $driver "sqlite") (not .Values.config.existingConfigMap) (not $fromEnv) (not .Values.extraEnvFrom) -}}
true
{{- end -}}
{{- end }}

{{/* Fail on values that can't work, before anything is installed. */}}
{{- define "proxy.validate" -}}
{{- if and (gt (int .Values.replicaCount) 1) (include "proxy.sqliteForCertain" .) -}}
{{- fail "replicaCount > 1 needs Postgres: set config.data.database.driver to postgres and supply PROXY_DATABASE_URL through extraEnv. Replicas can't share a SQLite file." -}}
{{- end -}}
{{- if and .Values.ingress.enabled .Values.httpRoute.enabled -}}
{{- fail "ingress.enabled and httpRoute.enabled are both set; pick one" -}}
{{- end -}}
{{- end }}
