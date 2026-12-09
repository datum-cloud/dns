#!/usr/bin/env bash
# Model-check SPEC under each CFG and print one summary line per configuration.
# Usage: proof/run.sh SPEC CFG...   (EVERYSTATE overrides the checker binary)
set -euo pipefail
es=${EVERYSTATE:-everystate}
spec=$1
shift
if [ "$#" -eq 0 ]; then
  echo "no configurations given" >&2
  exit 1
fi
for cfg in "$@"; do
  out=$("$es" -workers auto -json -config "$cfg" "$spec" | tail -1 || true)
  if ! line=$(jq -ec '{status, name, distinct}' <<<"$out" 2>/dev/null); then
    echo "$cfg: no result from $es" >&2
    exit 1
  fi
  printf '%-32s %s\n' "$cfg" "$line"
done
