{{/*
Managed bootstrap/keyring Secret written by the server. Empty defaults to
"<fullname>-server-raft-keyring".
*/}}
{{- define "gohookbridge.raftBootstrapSecret" -}}
{{- .Values.server.raft.tls.bootstrapSecret | default (printf "%s-server-raft-keyring" (include "gohookbridge.fullname" .)) -}}
{{- end }}

{{/*
Shared at-rest KEK Secret name: existingSecret wins, else secretName, else
"<fullname>-at-rest".
*/}}
{{- define "gohookbridge.kekSecretName" -}}
{{- if .Values.encryption.kek.existingSecret -}}
{{- .Values.encryption.kek.existingSecret -}}
{{- else -}}
{{- .Values.encryption.kek.secretName | default (printf "%s-at-rest" (include "gohookbridge.fullname" .)) -}}
{{- end -}}
{{- end }}

{{/*
Validate Raft/StatefulSet lifecycle values. Fails the render before any
cluster change when TLS, PKI mode, KEK, replicas, or grace is invalid.
*/}}
{{- define "gohookbridge.validateRaft" -}}
{{- $tls := .Values.server.raft.tls -}}
{{- if not $tls.enabled -}}
{{- fail "server.raft.tls.enabled must be true: plaintext StatefulSet lifecycle is not supported" -}}
{{- end -}}
{{- if not (has $tls.mode (list "in-band" "manual")) -}}
{{- fail (printf "server.raft.tls.mode must be in-band or manual, got %q" $tls.mode) -}}
{{- end -}}
{{- if not (has $tls.pkiMode (list "self-signed" "shared-ca")) -}}
{{- fail (printf "server.raft.tls.pkiMode must be self-signed or shared-ca, got %q" $tls.pkiMode) -}}
{{- end -}}
{{- if and (eq $tls.mode "manual") (ne $tls.pkiMode "shared-ca") -}}
{{- fail "server.raft.tls.mode=manual requires pkiMode=shared-ca" -}}
{{- end -}}
{{- $kek := .Values.encryption.kek -}}
{{- if and (not $kek.existingSecret) (not $kek.createSecret) -}}
{{- fail "server.raft requires a shared KEK: set encryption.kek.createSecret=true or encryption.kek.existingSecret" -}}
{{- end -}}
{{- $replicas := int .Values.server.replicas -}}
{{- if lt $replicas 1 -}}
{{- fail (printf "server.replicas must be >= 1, got %d" $replicas) -}}
{{- end -}}
{{- $grace := int .Values.server.terminationGracePeriodSeconds -}}
{{- if lt $grace 15 -}}
{{- fail (printf "server.terminationGracePeriodSeconds must be >= 15, got %d" $grace) -}}
{{- end -}}
{{- end }}

{{/*
Raft advertise FQDN for the pod hostname (POD_NAME is expanded by the shell).
*/}}
{{- define "gohookbridge.raftAdvertise" -}}
{{- $name := include "gohookbridge.fullname" . -}}
{{- $ns := .Release.Namespace -}}
{{- $domain := .Values.server.raft.clusterDomain | default "cluster.local" -}}
{{- $host := printf "%s-server-headless.%s.svc" $name $ns -}}
{{- if $domain }}{{- $host = printf "%s.%s" $host $domain }}{{ end -}}
{{- printf "$(POD_NAME).%s:%v" $host .Values.server.raftPort -}}
{{- end }}

 {{/*
Pre-created CA-only Secret name (public ca.crt).
*/}}
{{- define "gohookbridge.serverTLSCASecret" -}}
{{- .Values.server.raft.tls.caSecret | default (printf "%s-server-tls-ca" (include "gohookbridge.fullname" .)) -}}
{{- end }}

{{/*
Pre-created node-set Secret name (ca.crt + <ordinal>.crt/.key).
*/}}
{{- define "gohookbridge.serverTLSNodesSecret" -}}
{{- .Values.server.raft.tls.nodesSecret | default (printf "%s-server-tls-nodes" (include "gohookbridge.fullname" .)) -}}
{{- end }}

{{/*
Expand the name of the chart.
*/}}
{{- define "gohookbridge.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "gohookbridge.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "gohookbridge.labels" -}}
helm.sh/chart: {{ include "gohookbridge.name" . }}-{{ .Chart.Version | replace "+" "_" }}
app.kubernetes.io/name: {{ include "gohookbridge.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Encryption secret name
*/}}
{{- define "gohookbridge.encryptionSecretName" -}}
{{- if .Values.encryption.existingSecret }}
{{- .Values.encryption.existingSecret }}
{{- else }}
{{- include "gohookbridge.fullname" . }}-encryption-key
{{- end }}
{{- end }}

{{/*
Resolve server.publicPort to a canonical integer, validating it. Accepts an
unquoted integer (8082) or a quoted numeric string ("8082"). Fails the render
on any non-numeric value so a misconfigured port cannot silently disable the
public listener (sprig's int/cast.ToInt would coerce garbage to 0). 0 (or
unset) is the disabled sentinel and renders byte-identically to the
pre-change chart.
*/}}
{{- define "gohookbridge.publicPort" -}}
{{- $raw := .Values.server.publicPort -}}
{{- if eq (kindOf $raw) "string" -}}
  {{- $t := trim $raw | trimAll "\"" -}}
  {{- if regexMatch `^[0-9]+$` $t -}}
    {{- atoi $t -}}
  {{- else -}}
    {{- fail (printf "server.publicPort must be a non-negative integer (0 disables the public listener), got %q" $raw) -}}
  {{- end -}}
{{- else if eq (kindOf $raw) "int" -}}
  {{- $raw -}}
{{- else if eq (kindOf $raw) "int64" -}}
  {{- $raw -}}
{{- else if eq (kindOf $raw) "float64" -}}
  {{- printf "%.0f" $raw -}}
{{- else if eq (kindOf $raw) "invalid" -}}
  {{- "0" -}}
{{- else -}}
  {{- fail (printf "server.publicPort has unsupported type %s" (kindOf $raw)) -}}
{{- end -}}
{{- end -}}

{{/*
Validate the auth configuration: at least one provider is required. Fails the
render when internal auth is disabled and no OIDC providers are configured, or
when a stale "auth" key is nested inside bootstrap.config.
*/}}
{{- define "gohookbridge.validateAuth" -}}
{{- $internal := .Values.server.auth.internal.enabled -}}
{{- $providers := .Values.server.auth.oidc.providers | default list -}}
{{- if and (not $internal) (eq (len $providers) 0) -}}
{{- fail "server.auth: at least one auth provider is required - set server.auth.internal.enabled=true or configure at least one server.auth.oidc.providers entry" -}}
{{- end -}}
{{- if hasKey .Values.server.bootstrap.config "auth" -}}
{{- fail "server.bootstrap.config must not contain an 'auth' key - use server.auth.* instead" -}}
{{- end -}}
{{- end -}}
