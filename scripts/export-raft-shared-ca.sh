#!/usr/bin/env bash
#
# export-raft-shared-ca.sh — one-time offline export of the active SharedCA
# from the managed Raft bootstrap Secret, for a supported downgrade.
#
# This is an operator tool, never called by the server. It refuses to export
# while a rotation is in flight (two keys), writes mode-0600 files, and never
# prints key material.
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
Usage: export-raft-shared-ca.sh --namespace NS --secret NAME --out DIR \
         [--kubeconfig PATH]
EOF
  exit 2
}

NAMESPACE=""
SECRET=""
OUT=""
KUBECONFIG_PATH=""

while [ $# -gt 0 ]; do
  case "$1" in
    --namespace) NAMESPACE="$2"; shift 2 ;;
    --secret) SECRET="$2"; shift 2 ;;
    --out) OUT="$2"; shift 2 ;;
    --kubeconfig) KUBECONFIG_PATH="$2"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done

[ -n "$NAMESPACE" ] && [ -n "$SECRET" ] && [ -n "$OUT" ] || usage
command -v kubectl >/dev/null 2>&1 || { echo "kubectl is required" >&2; exit 1; }
command -v base64 >/dev/null 2>&1 || { echo "base64 is required" >&2; exit 1; }

KUBECTL=(kubectl)
[ -n "$KUBECONFIG_PATH" ] && KUBECTL=(kubectl --kubeconfig "$KUBECONFIG_PATH")

keyring="$("${KUBECTL[@]}" -n "$NAMESPACE" get secret "$SECRET" \
  -o jsonpath='{.data.keyring\.json}' 2>/dev/null || true)"
if [ -n "$keyring" ]; then
  decoded="$(printf '%s' "$keyring" | base64 -d 2>/dev/null || true)"
  key_count="$(printf '%s' "$decoded" | grep -o '"id"' | wc -l | tr -d ' ')"
  if [ "${key_count:-0}" -gt 1 ]; then
    echo "refusing to export during STAGED/ACTIVE_DUAL (found $key_count keys); wait for the settled single-key state" >&2
    exit 1
  fi
fi

umask 077
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"

tmp_cert="$(mktemp "$OUT/.ca.crt.XXXXXX")"
tmp_key="$(mktemp "$OUT/.ca.key.XXXXXX")"
cleanup() { rm -f "$tmp_cert" "$tmp_key"; }
trap cleanup EXIT

"${KUBECTL[@]}" -n "$NAMESPACE" get secret "$SECRET" \
  -o jsonpath='{.data.ca\.crt}' | base64 -d >"$tmp_cert"
"${KUBECTL[@]}" -n "$NAMESPACE" get secret "$SECRET" \
  -o jsonpath='{.data.ca\.key}' | base64 -d >"$tmp_key"

[ -s "$tmp_cert" ] || { echo "Secret has no ca.crt" >&2; exit 1; }
[ -s "$tmp_key" ] || { echo "Secret has no ca.key" >&2; exit 1; }

chmod 0600 "$tmp_cert" "$tmp_key"
mv "$tmp_cert" "$OUT/ca.crt"
mv "$tmp_key" "$OUT/ca.key"

cat <<EOF
Exported the active SharedCA to $OUT/ca.crt and $OUT/ca.key (mode 0600).

Downgrade only from a Ready, converged, single-key SharedCA. Generate matching
per-pod leaves with scripts/generate-raft-certs.sh --ca-cert ... --ca-key ...,
restore the manual values/node Secret one pod at a time, and never roll back
during STAGED/ACTIVE_DUAL or directly from self-signed.

No key material was printed.
EOF
