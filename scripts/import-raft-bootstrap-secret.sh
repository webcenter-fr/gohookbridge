#!/usr/bin/env bash
#
# import-raft-bootstrap-secret.sh — one-time offline import of an existing
# manual SharedCA into the managed Raft bootstrap Secret.
#
# This is an operator tool, never called by the server. It creates the
# DISTINCT managed Secret used by SecretBootstrapProvider (ca.crt/ca.key,
# cluster identity, bootstrap token, bootstrap state, generation) and refuses
# to overwrite an existing managed Secret. It never prints key material.
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
Usage: import-raft-bootstrap-secret.sh --namespace NS --secret NAME \
         --ca-cert PATH --ca-key PATH [--generation N] [--bootstrap-state ready|claimed] \
         [--kubeconfig PATH]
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

while [ $# -gt 0 ]; do
  case "$1" in
    --namespace) NAMESPACE="$2"; shift 2 ;;
    --secret) SECRET="$2"; shift 2 ;;
    --ca-cert) CA_CERT="$2"; shift 2 ;;
    --ca-key) CA_KEY="$2"; shift 2 ;;
    --generation) GENERATION="$2"; shift 2 ;;
    --bootstrap-state) BOOTSTRAP_STATE="$2"; shift 2 ;;
    --kubeconfig) KUBECONFIG_PATH="$2"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done

[ -n "$NAMESPACE" ] && [ -n "$SECRET" ] && [ -n "$CA_CERT" ] && [ -n "$CA_KEY" ] || usage
[ -r "$CA_CERT" ] || { echo "--ca-cert must be a readable file" >&2; exit 2; }
[ -r "$CA_KEY" ] || { echo "--ca-key must be a readable file" >&2; exit 2; }
case "$GENERATION" in
  ''|*[!0-9]*) echo "--generation must be a non-negative integer" >&2; exit 2 ;;
esac
case "$BOOTSTRAP_STATE" in
  ready|claimed) ;;
  *) echo "--bootstrap-state must be ready or claimed" >&2; exit 2 ;;
esac
command -v kubectl >/dev/null 2>&1 || { echo "kubectl is required" >&2; exit 1; }
command -v openssl >/dev/null 2>&1 || { echo "openssl is required" >&2; exit 1; }

KUBECTL=(kubectl)
[ -n "$KUBECONFIG_PATH" ] && KUBECTL=(kubectl --kubeconfig "$KUBECONFIG_PATH")

if "${KUBECTL[@]}" -n "$NAMESPACE" get secret "$SECRET" >/dev/null 2>&1; then
  echo "refusing to overwrite existing Secret $NAMESPACE/$SECRET" >&2
  echo "if it is only the chart's empty stub (no ca.crt data), delete it and re-run: kubectl -n $NAMESPACE delete secret $SECRET" >&2
  exit 1
fi

cert_pub="$(mktemp)"
key_pub="$(mktemp)"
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
