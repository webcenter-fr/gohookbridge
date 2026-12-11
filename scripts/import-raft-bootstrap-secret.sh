#!/usr/bin/env bash
#
# import-raft-bootstrap-secret.sh — one-time offline import of an existing
# manual SharedCA into the managed Raft bootstrap Secret.
#
# This is an operator tool, never called by the server. It supports two
# mutually exclusive paths:
#
#   1. Raw import: the legacy CA certificate AND private key are available.
#   2. Generated dual-trust import (go-raft v1.1.2): only the public legacy CA
#      certificate is available. The provider mints a new SharedCA and keeps the
#      legacy CA as a certificate-only trust anchor.
#
# It refuses to overwrite an existing managed Secret and never prints key
# material or the KEK.
set -euo pipefail
umask 077

usage() {
  cat >&2 <<'EOF'
Usage:
  Raw import (legacy CA certificate and private key are available):
    import-raft-bootstrap-secret.sh --namespace NS --secret NAME \
      --ca-cert PATH --ca-key PATH [--generation N] \
      [--bootstrap-state ready|claimed] [--kubeconfig PATH]

  Generated dual-trust import (go-raft v1.1.2, legacy private key unavailable):
    import-raft-bootstrap-secret.sh --namespace NS --secret NAME \
      --generate-managed-ca --legacy-ca-cert PATH --legacy-ca-sha256 HEX \
      --cluster-id ID --generation N --at-rest-key-file PATH \
      [--ca-validity DUR] [--kubeconfig PATH]

The generated path requires GOHOOKBRIDGE_BIN to point at a gohookbridge build
that consumes go-raft v1.1.2 (default: "gohookbridge" on PATH).
EOF
  exit 2
}

NAMESPACE=""
SECRET=""
CA_CERT=""
CA_KEY=""
GENERATION="0"
BOOTSTRAP_STATE="ready"
KUBECONFIG_PATH=""

GENERATE_MANAGED_CA="false"
LEGACY_CA_CERT=""
LEGACY_CA_SHA256=""
CLUSTER_ID=""
AT_REST_KEY_FILE=""
CA_VALIDITY="262800h"

fail() {
  echo "$*" >&2
  exit 2
}

while [ $# -gt 0 ]; do
  case "$1" in
    --namespace) NAMESPACE="$2"; shift 2 ;;
    --secret) SECRET="$2"; shift 2 ;;
    --ca-cert) CA_CERT="$2"; shift 2 ;;
    --ca-key) CA_KEY="$2"; shift 2 ;;
    --generation) GENERATION="$2"; shift 2 ;;
    --bootstrap-state) BOOTSTRAP_STATE="$2"; shift 2 ;;
    --kubeconfig) KUBECONFIG_PATH="$2"; shift 2 ;;
    --generate-managed-ca) GENERATE_MANAGED_CA="true"; shift ;;
    --legacy-ca-cert) LEGACY_CA_CERT="$2"; shift 2 ;;
    --legacy-ca-sha256) LEGACY_CA_SHA256="$2"; shift 2 ;;
    --cluster-id) CLUSTER_ID="$2"; shift 2 ;;
    --at-rest-key-file) AT_REST_KEY_FILE="$2"; shift 2 ;;
    --ca-validity) CA_VALIDITY="$2"; shift 2 ;;
    -h|--help) usage ;;
    *) fail "unknown argument: $1" ;;
  esac
done

[ -n "$NAMESPACE" ] && [ -n "$SECRET" ] || usage
case "$GENERATION" in
  ''|*[!0-9]*) fail "--generation must be a non-negative integer" ;;
esac
if [ "$GENERATE_MANAGED_CA" = "true" ] && [ "$GENERATION" = "0" ]; then
  fail "--generation must be a non-zero integer for the generated import (go-raft requires an explicit generation)"
fi
case "$BOOTSTRAP_STATE" in
  ready|claimed) ;;
  *) fail "--bootstrap-state must be ready or claimed" ;;
esac
command -v kubectl >/dev/null 2>&1 || { echo "kubectl is required" >&2; exit 1; }
command -v openssl >/dev/null 2>&1 || { echo "openssl is required" >&2; exit 1; }

# Both import paths are mutually exclusive.
if [ "$GENERATE_MANAGED_CA" = "true" ]; then
  [ -z "$CA_CERT" ] && [ -z "$CA_KEY" ] || fail "--generate-managed-ca is mutually exclusive with --ca-cert/--ca-key"
  [ -n "$LEGACY_CA_CERT" ] && [ -n "$LEGACY_CA_SHA256" ] && [ -n "$CLUSTER_ID" ] && [ -n "$AT_REST_KEY_FILE" ] \
    || fail "--generate-managed-ca requires --legacy-ca-cert, --legacy-ca-sha256, --cluster-id, --generation, and --at-rest-key-file"
  [ "$BOOTSTRAP_STATE" = "ready" ] || fail "the generated import always creates bootstrap-state=ready"
  [ -r "$LEGACY_CA_CERT" ] || fail "--legacy-ca-cert must be a readable file"
  [ -r "$AT_REST_KEY_FILE" ] || fail "--at-rest-key-file must be a readable KEK file"
  [ -s "$AT_REST_KEY_FILE" ] || fail "--at-rest-key-file must not be empty (a nil sealer would store the new key in plaintext)"
else
  [ -n "$CA_CERT" ] && [ -n "$CA_KEY" ] || usage
  [ -z "$LEGACY_CA_CERT" ] && [ -z "$LEGACY_CA_SHA256" ] && [ -z "$CLUSTER_ID" ] && [ -z "$AT_REST_KEY_FILE" ] \
    || fail "--legacy-ca-cert/--legacy-ca-sha256/--cluster-id/--at-rest-key-file require --generate-managed-ca"
  [ -r "$CA_CERT" ] || fail "--ca-cert must be a readable file"
  [ -r "$CA_KEY" ] || fail "--ca-key must be a readable file"
fi
if [ -n "$KUBECONFIG_PATH" ]; then
  [ -r "$KUBECONFIG_PATH" ] || fail "--kubeconfig must be a readable file"
fi

KUBECTL=(kubectl)
[ -n "$KUBECONFIG_PATH" ] && KUBECTL=(kubectl --kubeconfig "$KUBECONFIG_PATH")

# Refuse ANY existing Secret: a same-identity Secret is just as dangerous as a
# different one because resuming must reuse the original Secret, CA, and KEK.
if ! existing="$("${KUBECTL[@]}" -n "$NAMESPACE" get secret "$SECRET" --ignore-not-found -o name)"; then
  echo "cannot verify whether Secret $NAMESPACE/$SECRET exists; refusing to continue" >&2
  exit 1
fi
if [ -n "$existing" ]; then
  echo "refusing to overwrite existing Secret $NAMESPACE/$SECRET (resume reuses the original Secret, CA, and KEK)" >&2
  exit 1
fi

normalize_sha256() {
  printf '%s' "$1" | tr -d ':[:space:]' | tr 'A-F' 'a-f'
}

check_legacy_ca() {
  local cert_path="$1" expected="$2" normalized actual
  normalized="$(normalize_sha256 "$expected")"
  case "$normalized" in
    ''|*[!0-9a-f]*) fail "--legacy-ca-sha256 must be a 64-character hex SHA-256" ;;
  esac
  [ "${#normalized}" -eq 64 ] || fail "--legacy-ca-sha256 must be a 64-character hex SHA-256"
  [ "$(grep -c 'BEGIN CERTIFICATE' "$cert_path")" -eq 1 ] \
    || fail "--legacy-ca-cert must contain exactly one certificate"
  openssl x509 -in "$cert_path" -noout >/dev/null 2>&1 \
    || fail "--legacy-ca-cert is not a valid certificate"
  actual="$(openssl x509 -in "$cert_path" -noout -fingerprint -sha256 2>/dev/null | sed 's/^.*=//')" \
    || fail "cannot compute the legacy CA fingerprint"
  [ "$(normalize_sha256 "$actual")" = "$normalized" ] \
    || fail "legacy CA SHA-256 mismatch: got $(normalize_sha256 "$actual"), want $normalized"
  openssl x509 -in "$cert_path" -noout -checkend 0 >/dev/null 2>&1 \
    || fail "legacy CA certificate is expired; the trust anchor must remain valid for the whole migration"
  openssl x509 -in "$cert_path" -noout -text 2>/dev/null | grep -q 'CA:TRUE' \
    || fail "legacy certificate is not a CA"
}

if [ "$GENERATE_MANAGED_CA" = "true" ]; then
  check_legacy_ca "$LEGACY_CA_CERT" "$LEGACY_CA_SHA256"

  BIN="${GOHOOKBRIDGE_BIN:-gohookbridge}"
  command -v "$BIN" >/dev/null 2>&1 \
    || { echo "the gohookbridge binary (go-raft v1.1.2) is required; set GOHOOKBRIDGE_BIN" >&2; exit 1; }

  if [ -n "$KUBECONFIG_PATH" ]; then
    KUBECONFIG="$KUBECONFIG_PATH" "$BIN" server raft-bootstrap-import \
      --namespace "$NAMESPACE" \
      --secret "$SECRET" \
      --legacy-ca-cert "$LEGACY_CA_CERT" \
      --legacy-ca-sha256 "$(normalize_sha256 "$LEGACY_CA_SHA256")" \
      --cluster-id "$CLUSTER_ID" \
      --generation "$GENERATION" \
      --at-rest-key-file "$AT_REST_KEY_FILE" \
      --ca-validity "$CA_VALIDITY"
  else
    "$BIN" server raft-bootstrap-import \
      --namespace "$NAMESPACE" \
      --secret "$SECRET" \
      --legacy-ca-cert "$LEGACY_CA_CERT" \
      --legacy-ca-sha256 "$(normalize_sha256 "$LEGACY_CA_SHA256")" \
      --cluster-id "$CLUSTER_ID" \
      --generation "$GENERATION" \
      --at-rest-key-file "$AT_REST_KEY_FILE" \
      --ca-validity "$CA_VALIDITY"
  fi
  exit 0
fi

cert_pub="$(mktemp)"
key_pub="$(mktemp)"
chmod 600 "$cert_pub" "$key_pub"
cleanup() { rm -f "$cert_pub" "$key_pub"; }
trap cleanup EXIT
openssl x509 -in "$CA_CERT" -pubkey -noout >"$cert_pub" 2>/dev/null || {
  echo "--ca-cert is not a valid certificate" >&2; exit 2;
}
openssl pkey -in "$CA_KEY" -pubout >"$key_pub" 2>/dev/null || {
  echo "--ca-key is not a valid private key" >&2; exit 2;
}
cmp -s "$cert_pub" "$key_pub" || { echo "--ca-cert and --ca-key do not match" >&2; exit 2; }

CLUSTER_ID="$(openssl rand -hex 16)"
BOOTSTRAP_TOKEN="$(openssl rand -hex 32)"

"${KUBECTL[@]}" -n "$NAMESPACE" create secret generic "$SECRET" \
  --from-file=ca.crt="$CA_CERT" \
  --from-file=ca.key="$CA_KEY" \
  --from-literal=cluster-id="$CLUSTER_ID" \
  --from-literal=bootstrap-token="$BOOTSTRAP_TOKEN" \
  --from-literal=bootstrap-state="$BOOTSTRAP_STATE" \
  --from-literal=generation="$GENERATION" >/dev/null

cat <<EOF
Created managed Raft bootstrap Secret $NAMESPACE/$SECRET.

Next steps (see docs/raft-operations.md):
  1. First upgrade with server.raft.tls.mode=manual, pkiMode=shared-ca, keyringRotation=false.
  2. Roll one pod at a time and verify membership, Ready status, writes, and NATS/SSE.
  3. Switch to mode=in-band with pkiMode=shared-ca and roll one pod at a time.
  4. Only then consider self-signed migration.

No key material was printed.
EOF
