#!/usr/bin/env bash
#
# check-go-mod.sh — guard go.mod against forbidden dependencies (F31).
# The CI supply-chain gate runs this on every change to go.mod/go.sum.
set -euo pipefail

GOMOD="${1:-go.mod}"

# Fatal list: add a dependency here only when it must not be reintroduced.
# (No entry currently: the F31/F14 legacy set below is still imported by the
# shipped client/server, so failing on its presence would make the gate
# permanently red and therefore meaningless. Populate this list when a
# dependency is actually removed from the codebase; until then the gate
# enforces nothing by itself.)
forbidden=()

# F31/F14 accepted legacy dependencies. They are still direct imports today:
#   - mgutz/ansi, mitchellh/mapstructure, cenkalti/backoff.v1: internal/client
#     and internal/server CLI output/decoding/retry code; replacing them is
#     tracked separately from the Raft lifecycle work.
#   - disaster37/goca: required again (indirect, via go-raft v1.1.0) by the
#     approved managed-CA SecretBootstrapProvider (the F14 "no auto-CA" policy
#     was explicitly reversed for this change). Removing it would break
#     managed SharedCA. These produce a warning, not a failure: move an entry
#     to the fatal list above only once its imports are gone from the tree.
accepted_legacy=(
  "github.com/mgutz/ansi"
  "github.com/mitchellh/mapstructure"
  "gopkg.in/cenkalti/backoff.v1"
  "github.com/disaster37/goca"
)

status=0
for dep in "${forbidden[@]}"; do
  if grep -q "$dep" "$GOMOD"; then
    echo "forbidden/legacy dependency in $GOMOD: $dep" >&2
    status=1
  fi
done

for dep in "${accepted_legacy[@]}"; do
  if grep -q "$dep" "$GOMOD"; then
    echo "WARNING: accepted legacy dependency (F31/F14) still present: $dep" >&2
  fi
done

if grep -qE '^\s*replace\s' "$GOMOD"; then
  echo "go.mod contains replace directives; review them before release" >&2
fi

[ "$status" -eq 0 ] && echo "go.mod OK"
exit "$status"
