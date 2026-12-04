#!/usr/bin/env bash
# 05 · M3 BFT fault tolerance with 7 real validators (quorum 5, 5 s blocks):
#      normal operation, certificate size, CPU, then stop validators one by one:
#      2 down -> chain continues; 3 down -> chain halts; restore -> resumes; no fork.
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; W=$BIN/pqwallet; HTTPBASE=18620; R=http://127.0.0.1:18620

step "7 validators, full PSK mesh"
devnet "$D" 7 1 5
start_validators "$D" 7 31200
check "chain reaches height 4" wait_height $R 4 60
h=$(head_of $R)
c=$(rpc $R pq_getCommitCert "[\"$(printf '0x%x' "$h")\"]")
say "head certificate: $c"
expect_ge "head certificate signatures (quorum 5 of 7)" "$(jget 'len(d["signerIndexes"])' <<< "$c")" 5
run rpc $R pq_getValidators
run rpc $R pq_consensusStatus

step "transfer through the network"
run "$W" transfer --rpc $R --key "$(ls "$D"/keystore/UTC*)" --password-file "$D/password.txt" \
  --to 0x00000000000000000000000000000000000000cc --value 3.5 --wait
expect_eq "recipient balance" "$($W balance --rpc $R 0x00000000000000000000000000000000000000cc | cut -d' ' -f1)" "3.5"

step "resource usage (CPU% of one core, RSS MB) per validator"
sleep 10
for i in 0 1 2 3 4 5 6; do
  say "v$i: $(ps -o pcpu=,rss= -p "$(pid_of v$i)" | awk '{printf "%s%% CPU, %d MB", $1, $2/1024}')"
done
say "load average: $(cut -d' ' -f1-3 /proc/loadavg)"

progress() { local a b; a=$(head_of $R); sleep "$1"; b=$(head_of $R); echo $((b-a)); }
step "stop validators 6 and 5 (5/7 online = quorum)"
node_stop v6; node_stop v5
p=$(progress 30); expect_ge "blocks in 30 s with 5/7 online" "$p" 2
step "stop validator 4 (4/7 online < quorum)"
node_stop v4; sleep 8
p=$(progress 30); expect_eq "blocks in 30 s with 4/7 online (chain must halt, not fork)" "$p" 0
step "restart validator 4 (back to 5/7)"
start_validator "$D" 4 31200 7
p=$(progress 45); expect_ge "blocks in 45 s after recovery" "$p" 3
step "restart validators 5 and 6; all must converge on one chain"
start_validator "$D" 5 31200 7; start_validator "$D" 6 31200 7
sleep 30
h=$(( $(head_of $R) - 1 )); ref=$(hash_at $R "$h")
for i in 1 2 3 4 5 6; do
  expect_eq "validator $i block $h hash" "$(hash_at "http://127.0.0.1:$((HTTPBASE+i))" "$h")" "$ref"
done
say "blocks committed after a round change (validator 0): $(grep -c 'committed block.*round=[1-9]' "$D/v0.log" || true)"
expect_eq "EQUIVOCATION (double-sign) reports" "$(cat "$D"/*.log | grep -c EQUIVOCATION || true)" 0
save_logs; finish
