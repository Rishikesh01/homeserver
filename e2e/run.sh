#!/bin/bash
# `make e2e`: builds the rig from nothing, makes the state every scenario starts from (base.sh),
# and runs the scenarios in e2e/scenarios — all of them in order, or the ones named. It stops at
# the first check that fails, prints what passed and what didn't, and exits non-zero then.
#
#   e2e/run.sh                   everything
#   e2e/run.sh move-app          one scenario (what it needs from another, it makes itself)
#   E2E_KEEP=1 e2e/run.sh …      on the rig that is up, as it is, instead of building it again
set -uo pipefail
. "$(dirname "$0")/lib.sh"
all="everyday remote-access move-app move-safety move-paths corrupt-copy controlplane-backup"
wanted="${*:-$all}"
for s in $wanted; do [ -f "$E2E/scenarios/$s.sh" ] || { echo "no scenario called $s (there are: $all)" >&2; exit 2; }; done
started=$(date +%s)
mkdir -p "$LOGS"
results=()
finish() {
  printf '\n== e2e summary ==\n'
  printf '  %s\n' "${results[@]}"
  for s in $wanted; do grep -q "^$s " <<<"$(printf '%s\n' "${results[@]}")" || echo "  $s  not run"; done
  echo "  total $(( ($(date +%s) - started) / 60 ))m$(( ($(date +%s) - started) % 60 ))s; logs in e2e/_run/logs; the rig is left up (make e2e-down removes it)"
  exit "$1"
}
# part NAME CMD…: one part of the run, its output shown and kept, its checks counted.
part() {
  local name="$1" s rc; shift; s=$(date +%s)
  say "$name"
  SCENARIO="$name" "$@" 2>&1 | tee "$LOGS/$name.log"; rc=${PIPESTATUS[0]}
  local n; n=$(grep -c '^   ok ' "$LOGS/$name.log")
  if [ "$rc" = 0 ]; then results+=("$name  passed  ($n checks, $(( $(date +%s) - s ))s)")
  else results+=("$name  FAILED  after $n checks: $(grep -m1 '^   FAIL' "$LOGS/$name.log" | sed 's/^   FAIL  //')"); finish 1; fi
}
if [ -z "${E2E_KEEP:-}" ]; then "$E2E/down.sh"; fi
part rig "$E2E/up.sh"
part base "$E2E/base.sh"
for s in $wanted; do part "$s" "$E2E/scenarios/$s.sh"; done
finish 0
