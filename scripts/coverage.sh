#!/usr/bin/env bash
# Count every Go statement in the node, excluding generated RPC bindings.
set -euo pipefail
cd "$(dirname "$0")/.."
profile=$(mktemp)
trap 'rm -f "$profile"' EXIT
go test -race -count=1 -coverprofile="$profile" ./cmd/... ./internal/...
# A rounded percentage can hide individual uncovered statements.
awk '
  NR == 1 { next }
  { total += $2 }
  $3 == 0 && $2 > 0 { print "Uncovered:", $1; missing += $2 }
  END {
    printf "Covered %d/%d statements\n", total - missing, total
    if (!total || missing) exit 1
  }
' "$profile"
