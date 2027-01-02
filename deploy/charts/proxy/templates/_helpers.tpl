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
app.kubernetes.io/instance: {{ .Release.Name | quote }}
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

{{/*
proxy.secretPaths lists, space-separated, the paths in config.data whose key
names a secret (token, password, header_value, signing_key) and whose value
is set without a ${VAR} reference. Called with a dict of path and value.
*/}}
{{- define "proxy.secretPaths" -}}
{{- $path := .path -}}
{{- if kindIs "map" .value -}}
{{- range $key, $value := .value -}}
{{- $at := ternary (toString $key) (printf "%s.%s" $path (toString $key)) (eq $path "") -}}
{{- if or (kindIs "map" $value) (kindIs "slice" $value) -}}
{{- include "proxy.secretPaths" (dict "path" $at "value" $value) -}}
{{- else if and (has (lower (toString $key)) (list "token" "password" "header_value" "signing_key")) (not (kindIs "invalid" $value)) (ne (toString $value) "") (not (contains "${" (toString $value))) -}}
{{- printf "%s " $at -}}
{{- end -}}
{{- end -}}
{{- else if kindIs "slice" .value -}}
{{- range $index, $value := .value -}}
{{- include "proxy.secretPaths" (dict "path" (printf "%s[%d]" $path $index) "value" $value) -}}
{{- end -}}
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
{{- if and (not .Values.config.existingConfigMap) (not .Values.config.allowSecretsInConfigMap) -}}
{{- $data := .Values.config.data | default dict -}}
{{- $secrets := include "proxy.secretPaths" (dict "path" "" "value" $data) | trim | splitList " " | compact -}}
{{- $database := get $data "database" | default dict -}}
{{- $url := "" -}}
{{- if kindIs "map" $database -}}
{{- $url = get $database "url" | default "" | toString -}}
{{- end -}}
{{- /* A password as userinfo, as a query parameter or as a keyword DSN pair. */ -}}
{{- if or (regexMatch `://[^/@]*:[^/@]+@` $url) (regexMatch `(?i)[?&]password=[^&]` $url) (regexMatch `(?i)(^|\s)password\s*=\s*[^\s]` $url) -}}
{{- $secrets = append $secrets "database.url" -}}
{{- end -}}
{{- if $secrets -}}
{{- fail (printf "config.data would put secrets in the ConfigMap in plain text: %s. Write them as ${VAR} references and set the variables through extraEnv from a Secret (the database URL as PROXY_DATABASE_URL), or set config.allowSecretsInConfigMap=true." (join ", " $secrets)) -}}
{{- end -}}
{{- end -}}
{{- end }}
