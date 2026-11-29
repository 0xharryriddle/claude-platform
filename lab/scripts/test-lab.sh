#!/usr/bin/env bash
# Runs the whole lab suite: builds and starts the lab, checks the path, runs
# every measurement with its pass/fail threshold, then the failover again with
# BFD. Prints PASS/FAIL per measurement; exits non-zero on any FAIL. ~15 min.
set -uo pipefail
cd "$(dirname "$0")"
results=()
step() { # name, command...
  local name=$1; shift
  echo "=== $name"
  if "$@"; then results+=("PASS $name"); else results+=("FAIL $name"); fi
}
./up.sh >/dev/null 2>&1 || { echo "FAIL: up.sh"; exit 1; }
step "path (stream, 200 KB body)"     ./check-path.sh
step "2 failover (hold timer)"        ./failover.sh
step "3 L4 churn"                     ./l4-churn.sh
step "4 drain"                        ./drain.sh
step "5 DSR"                          ./dsr.sh
step "6 P2C"                          ./p2c.sh
step "7 outlier ejection"             ./outlier.sh
./up.sh --bfd >/dev/null 2>&1 && step "2 failover (BFD)" ./failover.sh
./up.sh >/dev/null 2>&1
echo; printf '%s\n' "${results[@]}"
! printf '%s\n' "${results[@]}" | grep -q '^FAIL'
