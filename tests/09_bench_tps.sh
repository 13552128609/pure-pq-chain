#!/usr/bin/env bash
# 09 · Throughput on 7 validators (5 s blocks, 4 MB block limit): 16 senders x 60
#      SLH-DSA-128s transfers, pre-signed, then submitted at once (cmd/pqbench).
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; HTTPBASE=18660; R=http://127.0.0.1:18660
devnet "$D" 7 1 5
start_validators "$D" 7 31600
check "chain reaches height 2" wait_height $R 2 60

step "pqbench (${SENDERS:-16} senders x ${TXS:-60} txs, SLH-DSA-SHAKE-128s)"
set +e
"$BIN/pqbench" --rpc $R --key "$(ls "$D"/keystore/UTC*)" --password-file "$D/password.txt" \
  --senders "${SENDERS:-16}" --txs "${TXS:-60}" 2>&1 | tee -a "$LOG"
rc=${PIPESTATUS[0]}
set -e
expect_eq "pqbench exit status" "$rc" 0
tps=$(grep -o 'sustained throughput: [0-9.]*' "$LOG" | awk '{print int($3)}')
expect_ge "sustained TPS (integer part)" "${tps:-0}" 1
say "validator CPU after the load: $(for i in 0 1 2 3 4 5 6; do ps -o pcpu= -p "$(pid_of v$i)" | xargs; done | paste -sd' ')"
h=$(( $(head_of $R) - 1 ))
for i in 1 2 3 4 5 6; do
  expect_eq "validator $i agrees on block $h" "$(hash_at "http://127.0.0.1:$((HTTPBASE+i))" "$h")" "$(hash_at $R "$h")"
done
expect_eq "EQUIVOCATION reports" "$(cat "$D"/*.log | grep -c EQUIVOCATION || true)" 0
save_logs; finish
