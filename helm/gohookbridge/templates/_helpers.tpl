{{/*
Managed bootstrap/keyring Secret written by the server. Empty defaults to
"<fullname>-server-raft-keyring".
*/}}
{{- define "gohookbridge.raftBootstrapSecret" -}}
{{- .Values.server.raft.tls.bootstrapSecret | default (printf "%s-server-raft-keyring" (include "gohookbridge.fullname" .)) -}}
{{- end }}

{{/*
Name of the per-release ValidatingAdmissionPolicy/binding that constrains the
server ServiceAccount's namespace-wide Secret create grant to the managed
bootstrap Secret.
*/}}
{{- define "gohookbridge.raftSecretGuardName" -}}
{{- printf "%s-%s-raft-secret-create" (include "gohookbridge.fullname" .) .Release.Namespace | trunc 63 | trimSuffix "-" -}}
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
{{- $wait := int .Values.server.raft.preStopWaitTimeoutSeconds -}}
{{- if and (ne $wait 0) (ne $wait 100) -}}
{{- fail (printf "server.raft.preStopWaitTimeoutSeconds must be 0 or 100, got %d" $wait) -}}
{{- end -}}
{{- $drain := sub (sub $grace $wait) 10 -}}
{{- if lt $drain 5 -}}
{{- fail (printf "server.terminationGracePeriodSeconds left %ds for the Raft drain (wait %ds + 10s cleanup); at least 5s is required" $drain $wait) -}}
{{- end -}}
{{- if ne $wait 0 -}}
{{- if ne $grace 180 -}}
{{- fail (printf "server.raft.preStopWaitTimeoutSeconds=100 requires terminationGracePeriodSeconds=180, got %d" $grace) -}}
{{- end -}}
{{- if lt $wait (add $drain 10) -}}
{{- fail (printf "server.raft.preStopWaitTimeoutSeconds (%ds) must be at least the higher ordinal drain (%ds) + 10s" $wait $drain) -}}
{{- end -}}
{{- end -}}
{{- if and .Values.serviceAccount.create .Values.server.raft.secretCreateGuard.enabled -}}
{{- if not (.Capabilities.APIVersions.Has "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy") -}}
{{- fail "server.raft.secretCreateGuard requires the admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy API; install it on a supported cluster with deploy-time permission to create cluster-scoped admission resources, or explicitly disable the guard for a non-production deployment" -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Kubernetes API CIDRs for the server egress policy. Resolution order:

1. networkPolicy.kubernetesApiCIDR (comma-separated to express dual-stack);
2. Helm lookup of the in-cluster "kubernetes" Service in the default namespace,
   rendered as a host route (/32 IPv4, /128 IPv6) on TCP 443 only.

An offline render (helm template, Argo CD, helm install --dry-run=client) has
no lookup result. The chart FAILS CLOSED in that case instead of guessing a
service CIDR: a wrong guess silently breaks startup on another cluster and a
service-wide CIDR over-permits. Set networkPolicy.kubernetesApiCIDR explicitly
for those renderers; it is a single, documented, least-privilege value.
*/}}
{{- define "gohookbridge.kubernetesApiCIDRs" -}}
{{- $cidrs := list -}}
{{- $explicit := .Values.networkPolicy.kubernetesApiCIDR | default "" -}}
{{- if $explicit -}}
  {{- range (splitList "," $explicit) -}}
    {{- $c := trim . -}}
    {{- if $c -}}
      {{- if contains "/" $c -}}
        {{- $cidrs = append $cidrs $c -}}
      {{- else if contains ":" $c -}}
        {{- $cidrs = append $cidrs (printf "%s/128" $c) -}}
      {{- else -}}
        {{- $cidrs = append $cidrs (printf "%s/32" $c) -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- else -}}
  {{- with lookup "v1" "Service" "default" "kubernetes" -}}
    {{- $ips := list -}}
    {{- with .spec.clusterIP -}}
      {{- if ne . "None" -}}{{- $ips = append $ips . -}}{{- end -}}
    {{- end -}}
    {{- range .spec.clusterIPs -}}
      {{- if ne . "None" -}}{{- $ips = append $ips . -}}{{- end -}}
    {{- end -}}
    {{- range $ips -}}
      {{- if contains ":" . -}}
        {{- $cidrs = append $cidrs (printf "%s/128" .) -}}
      {{- else -}}
        {{- $cidrs = append $cidrs (printf "%s/32" .) -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $cidrs = uniq $cidrs -}}
{{- if not $cidrs -}}
  {{- fail "networkPolicy.enabled=true requires the Kubernetes API egress endpoint, but Helm's lookup of the default/kubernetes Service returned no ClusterIP (offline render). Set networkPolicy.kubernetesApiCIDR to the API Service ClusterIP (for example 10.43.0.1). The chart never widens egress to 0.0.0.0/0 or the whole service CIDR." -}}
{{- end -}}
{{- join " " $cidrs -}}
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
