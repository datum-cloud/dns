#!/usr/bin/env bash
# Print the counterexample of SPEC under CFG, one step per line, showing only
# the variables that changed.
# Usage: proof/trace.sh SPEC CFG   (EVERYSTATE overrides the checker binary)
set -euo pipefail
es=${EVERYSTATE:-everystate}
"$es" -json -config "$2" "$1" | tail -1 | jq -er '
  if (.trace | length) == 0 then error("no counterexample") else . end
  | .trace as $t
  | range(0; $t | length) as $i
  | $t[$i].state as $s
  | (if $i == 0 then {} else $t[$i - 1].state end) as $p
  | "\($i + 1). \($t[$i].action // "Init"): "
    + ([$s | to_entries[] | select(.value != $p[.key])
        | select(.key | test("^(snap|sspec|sgen|salive)$") | not)
        | "\(.key)=\(.value)"] | join("  "))'
