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
Validate NetworkPolicy values that are unsafe or no longer supported. This is
called even when server.enabled=false so a bad configuration cannot sit
dormant until the server is turned on.
*/}}
{{- define "gohookbridge.validateNetworkPolicy" -}}
{{- if .Values.networkPolicy.kubernetesApiCIDR -}}
{{- fail "networkPolicy.kubernetesApiCIDR is no longer supported: a Service ClusterIP alone cannot describe the post-DNAT Kubernetes API endpoint. Replace it with networkPolicy.kubernetesApiEndpoints, a complete list of API address/port pairs (for example address 10.43.0.1 port 443 and address 192.168.0.1 port 6443)." -}}
{{- end -}}
{{- range .Values.networkPolicy.serverEgressCIDRs -}}
{{- $cidr := trim (toString .) -}}
{{- if or (eq $cidr "0.0.0.0/0") (eq $cidr "::/0") -}}
{{- fail (printf "networkPolicy.serverEgressCIDRs must not contain a network-wide CIDR (%q); list the narrowest reachable subnet instead" $cidr) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Convert one literal API host address into a host route (/32 IPv4, /128 IPv6).
Rejects CIDRs, brackets, whitespace, and unspecified addresses. Kubernetes
validates the final IP syntax as well.
*/}}
{{- define "gohookbridge.apiHostCIDR" -}}
{{- $addr := .address -}}
{{- if not (kindIs "string" $addr) -}}
{{- fail (printf "%s: address must be a string, got %s" .context (kindOf $addr)) -}}
{{- end -}}
{{- if eq (trim $addr) "" -}}
{{- fail (printf "%s: address must not be empty" .context) -}}
{{- end -}}
{{- if ne $addr (trim $addr) -}}
{{- fail (printf "%s: address %q must not contain surrounding whitespace" .context $addr) -}}
{{- end -}}
{{- if or (contains "/" $addr) (contains "[" $addr) (contains "]" $addr) -}}
{{- fail (printf "%s: address %q must be a literal host address, not a CIDR or bracketed IPv6 address" .context $addr) -}}
{{- end -}}
{{- if or (eq $addr "0.0.0.0") (eq $addr "::") -}}
{{- fail (printf "%s: address %q is the unspecified address and would over-permit egress" .context $addr) -}}
{{- end -}}
{{- if contains ":" $addr -}}
{{- if not (regexMatch `^(([0-9A-Fa-f]{1,4}:){7}[0-9A-Fa-f]{1,4}|([0-9A-Fa-f]{1,4}:){1,7}:|([0-9A-Fa-f]{1,4}:){1,6}:[0-9A-Fa-f]{1,4}|([0-9A-Fa-f]{1,4}:){1,5}(:[0-9A-Fa-f]{1,4}){1,2}|([0-9A-Fa-f]{1,4}:){1,4}(:[0-9A-Fa-f]{1,4}){1,3}|([0-9A-Fa-f]{1,4}:){1,3}(:[0-9A-Fa-f]{1,4}){1,4}|([0-9A-Fa-f]{1,4}:){1,2}(:[0-9A-Fa-f]{1,4}){1,5}|[0-9A-Fa-f]{1,4}:((:[0-9A-Fa-f]{1,4}){1,6})|:((:[0-9A-Fa-f]{1,4}){1,7}|:))$` $addr) -}}
{{- fail (printf "%s: address %q is not a valid IPv6 host address" .context $addr) -}}
{{- end -}}
{{- printf "%s/128" $addr -}}
{{- else -}}
{{- if not (regexMatch `^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])$` $addr) -}}
{{- fail (printf "%s: address %q is not a valid IPv4 host address" .context $addr) -}}
{{- end -}}
{{- printf "%s/32" $addr -}}
{{- end -}}
{{- end }}

{{/*
Kubernetes API egress rules as a deterministically sorted JSON array of
{cidr,port} objects. One rule per unique address/port pair.

Resolution order:
1. networkPolicy.kubernetesApiEndpoints: the complete explicit frontend plus
   backend set. Non-empty disables every lookup and never adds to discovery.
2. Helm lookup of both the frontend (default/kubernetes Service ClusterIPs and
   Service TCP ports) and the backend (EndpointSlice addresses selected by
   kubernetes.io/service-name=kubernetes and their own TCP ports). Both must
   resolve: kube-router evaluates egress after DNAT, so the Service ClusterIP
   alone is ineffective there.

An offline render (helm template, Argo CD, helm install --dry-run=client) has
no lookup result. The chart FAILS CLOSED instead of guessing: never 0.0.0.0/0,
::/0, a service CIDR, or a partially discovered set.
*/}}
{{- define "gohookbridge.kubernetesApiEgressRules" -}}
{{- $context := "networkPolicy.kubernetesApiEndpoints" -}}
{{- $pairs := list -}}
{{- $explicit := .Values.networkPolicy.kubernetesApiEndpoints | default list -}}
{{- if gt (len $explicit) 0 -}}
  {{- range $explicit -}}
    {{- $cidr := include "gohookbridge.apiHostCIDR" (dict "address" .address "context" $context) -}}
    {{- $port := .port -}}
    {{- $kind := kindOf $port -}}
    {{- if not (or (eq $kind "int") (eq $kind "int64") (eq $kind "float64")) -}}
      {{- fail (printf "%s: port must be an integer, got %s" $context $kind) -}}
    {{- end -}}
    {{- $n := int $port -}}
    {{- if ne (float64 $n) (float64 $port) -}}
      {{- fail (printf "%s: port must be a whole number, got %v" $context $port) -}}
    {{- end -}}
    {{- if or (lt $n 1) (gt $n 65535) -}}
      {{- fail (printf "%s: port must be between 1 and 65535, got %d" $context $n) -}}
    {{- end -}}
    {{- $pairs = append $pairs (printf "%s|%d" $cidr $n) -}}
  {{- end -}}
{{- else -}}
  {{- $svc := lookup "v1" "Service" "default" "kubernetes" -}}
  {{- if not $svc -}}
    {{- fail "networkPolicy.enabled=true requires the Kubernetes API egress endpoint, but Helm's lookup of the default/kubernetes Service returned nothing (offline render). Set networkPolicy.kubernetesApiEndpoints to the complete API address/port list, for example address 10.43.0.1 port 443 and address 192.168.0.1 port 6443. The chart never widens egress to 0.0.0.0/0 or a service-wide CIDR." -}}
  {{- end -}}
  {{- $svcIPs := list -}}
  {{- with dig "spec" "clusterIP" "" $svc -}}
    {{- if and . (ne . "None") -}}{{- $svcIPs = append $svcIPs . -}}{{- end -}}
  {{- end -}}
  {{- range (dig "spec" "clusterIPs" (list) $svc) -}}
    {{- if and . (ne . "None") -}}{{- $svcIPs = append $svcIPs . -}}{{- end -}}
  {{- end -}}
  {{- $svcIPs = uniq $svcIPs -}}
  {{- $svcPorts := list -}}
  {{- range (dig "spec" "ports" (list) $svc) -}}
    {{- $protocol := dig "protocol" "TCP" . -}}
    {{- if eq $protocol "TCP" -}}
      {{- $port := int (dig "port" 0 .) -}}
      {{- if gt $port 0 -}}{{- $svcPorts = append $svcPorts $port -}}{{- end -}}
    {{- end -}}
  {{- end -}}
  {{- $svcPorts = uniq $svcPorts -}}
  {{- if or (not $svcIPs) (not $svcPorts) -}}
    {{- fail "networkPolicy.enabled=true could not resolve the default/kubernetes Service frontend: the lookup returned no ClusterIP or no TCP port. Set networkPolicy.kubernetesApiEndpoints explicitly (frontend and backend pairs)." -}}
  {{- end -}}
  {{- range $ip := $svcIPs -}}
    {{- $cidr := include "gohookbridge.apiHostCIDR" (dict "address" $ip "context" "the default/kubernetes Service ClusterIP") -}}
    {{- range $port := $svcPorts -}}
      {{- $pairs = append $pairs (printf "%s|%d" $cidr $port) -}}
    {{- end -}}
  {{- end -}}

  {{- $slices := lookup "discovery.k8s.io/v1" "EndpointSlice" "default" "" -}}
  {{- if not $slices -}}
    {{- fail "networkPolicy.enabled=true requires the Kubernetes API backend endpoint, but Helm's lookup of discovery.k8s.io/v1 EndpointSlice in the default namespace returned nothing (offline render or missing list permission). Set networkPolicy.kubernetesApiEndpoints to the complete API address/port list. The chart never widens egress to 0.0.0.0/0 or a network-wide CIDR." -}}
  {{- end -}}
  {{- $backendFound := false -}}
  {{- range (dig "items" (list) $slices) -}}
    {{- if eq (dig "metadata" "labels" "kubernetes.io/service-name" "" .) "kubernetes" -}}
      {{- $addressType := dig "addressType" "" . -}}
      {{- if not (or (eq $addressType "IPv4") (eq $addressType "IPv6")) -}}
        {{- fail (printf "the kubernetes.io/service-name=kubernetes EndpointSlice uses unsupported addressType %q; only IPv4 and IPv6 API endpoints can be expressed as NetworkPolicy host routes" $addressType) -}}
      {{- end -}}
      {{- $addresses := list -}}
      {{- range (dig "endpoints" (list) .) -}}
        {{- range (dig "addresses" (list) .) -}}{{- $addresses = append $addresses . -}}{{- end -}}
      {{- end -}}
      {{- $addresses = uniq $addresses -}}
      {{- $ports := list -}}
      {{- range (dig "ports" (list) .) -}}
        {{- $protocol := dig "protocol" "TCP" . -}}
        {{- if eq $protocol "TCP" -}}
          {{- $port := int (dig "port" 0 .) -}}
          {{- if gt $port 0 -}}{{- $ports = append $ports $port -}}{{- end -}}
        {{- end -}}
      {{- end -}}
      {{- $ports = uniq $ports -}}
      {{- if and $addresses $ports -}}
        {{- range $ip := $addresses -}}
          {{- $cidr := include "gohookbridge.apiHostCIDR" (dict "address" $ip "context" "the kubernetes.io/service-name=kubernetes EndpointSlice address") -}}
          {{- range $port := $ports -}}
            {{- $pairs = append $pairs (printf "%s|%d" $cidr $port) -}}
          {{- end -}}
        {{- end -}}
        {{- $backendFound = true -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
  {{- if not $backendFound -}}
    {{- fail "networkPolicy.enabled=true found no usable Kubernetes API EndpointSlice (kubernetes.io/service-name=kubernetes) with IPv4/IPv6 addresses and a TCP port. Refusing to render a partial rule set; set networkPolicy.kubernetesApiEndpoints to the complete API address/port list." -}}
  {{- end -}}
{{- end -}}
{{- $pairs = uniq (sortAlpha $pairs) -}}
{{- if not $pairs -}}
  {{- fail "networkPolicy.enabled=true resolved no Kubernetes API egress address/port pair; set networkPolicy.kubernetesApiEndpoints explicitly. The chart never widens egress to 0.0.0.0/0 or a network-wide CIDR." -}}
{{- end -}}
{{- $entries := list -}}
{{- range $pair := $pairs -}}
  {{- $parts := splitList "|" $pair -}}
  {{- $entries = append $entries (printf "{\"cidr\":\"%s\",\"port\":%s}" (index $parts 0) (index $parts 1)) -}}
{{- end -}}
{{- printf "[%s]" (join "," $entries) -}}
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
Server Pod selector labels used by the server NetworkPolicies.

Chart 0.1.0 rendered server Pods with exactly {app.kubernetes.io/name,
app.kubernetes.io/component}; app.kubernetes.io/instance was added to the Pod
template later for the release-scoped preStop helper. A policy that keys on
instance therefore stops selecting the old Pods during the first rollout and
isolates them from their new peers (Raft/NATS never converge). Policy
selectors stay on the pre-existing pair so both generations are selected for
the whole rollout. The trade-off is intentional: because this pair carries no
release identity, two releases of this chart in one namespace cross-allow
server ingress/egress, so use one namespace per release when isolation matters.
*/}}
{{- define "gohookbridge.serverPolicySelectorLabels" -}}
app.kubernetes.io/name: {{ include "gohookbridge.name" . }}
app.kubernetes.io/component: server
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
