#!/usr/bin/env bash
# 01 · Go unit and integration tests (all packages), optionally with -race.
#   RACE=1 ./tests/01_unit.sh   additionally runs consensus/p2p/core under the race detector (~5 min)
. "$(dirname "$0")/lib.sh"
machine_info; build

step "go vet ./..."
check "go vet clean" bash -c "cd '$ROOT' && go vet ./..."

step "go test -v ./... (normal mode)"
set +e
(cd "$ROOT" && go test -count=1 -v ./... 2>&1) | tee -a "$LOG" | grep -E '^(--- |ok |FAIL|PASS$)' 
rc=${PIPESTATUS[0]}
set -e
expect_eq "go test exit status" "$rc" 0
say "test functions passed: $(grep -c '^--- PASS' "$LOG"), failed: $(grep -c '^--- FAIL' "$LOG" || true)"

if [ "${RACE:-0}" = 1 ]; then
  step "go test -race (consensus, p2p, core; timeouts x25)"
  set +e
  (cd "$ROOT" && go test -count=1 -race -timeout 30m ./consensus/ ./p2p/ ./core/ 2>&1) | tee -a "$LOG" | grep -E '^(ok |FAIL|WARNING: DATA RACE)'
  rc=${PIPESTATUS[0]}
  set -e
  expect_eq "race-mode test exit status" "$rc" 0
  expect_eq "data races reported" "$(grep -c 'WARNING: DATA RACE' "$LOG" || true)" 0
fi
finish
