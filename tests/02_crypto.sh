#!/usr/bin/env bash
# 02 · SLH-DSA correctness and performance:
#   - NIST ACVP vectors (CIRCL's own test suite)
#   - cross-implementation check against OpenSSL >= 3.5 (both directions, deterministic KAT)
#   - signing / verification benchmarks
. "$(dirname "$0")/lib.sh"
machine_info

step "NIST ACVP test vectors (cloudflare/circl sign/slhdsa)"
check "ACVP keyGen/sigGen/sigVer vectors" bash -c "cd '$ROOT' && go test -count=1 -run ACVP -v github.com/cloudflare/circl/sign/slhdsa"

step "CIRCL <-> OpenSSL cross check (-tags openssl)"
check "OpenSSL runtime has SLH-DSA" bash -c "openssl list -signature-algorithms | grep -q SLH-DSA-SHAKE-128s"
set +e
(cd "$ROOT" && go test -count=1 -tags openssl -v -run Cross ./crypto/pq/osslref/ 2>&1) | grep -vE '^[0-9A-F]{16}:error' | tee -a "$LOG" | grep -E '^(---|ok|FAIL|\s+osslref_test)'
rc=${PIPESTATUS[0]}
set -e
expect_eq "CIRCL and OpenSSL agree (sign/verify both ways, identical deterministic signatures)" "$rc" 0

step "benchmarks (single thread)"
run bash -c "cd '$ROOT' && go test -run xxx -bench . -benchtime 5x ./crypto/pq/ | grep Benchmark"
run bash -c "cd '$ROOT' && go test -tags openssl -run xxx -bench Sign128s -benchtime 3x ./crypto/pq/osslref/ | grep Benchmark"
finish
