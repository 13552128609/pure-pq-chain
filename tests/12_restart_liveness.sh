#!/usr/bin/env bash
# 12 · Restart liveness: stop or kill validators in the middle of a height
#      (after some of them have voted) and start them again. The double-sign
#      guard keeps every vote signed before the stop; the chain must resume
#      anyway (re-sent persisted votes, round timeouts), with no fork and no
#      equivocation. Regression for the devnet7 halt of 2026-12-09 at 10305.
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; N=7; P2P=31900; HTTPBASE=18690; R=http://127.0.0.1:18690

step "$N validators, 2 s blocks"
devnet "$D" $N 1 2
start_validators "$D" $N $P2P
check "chain reaches height 3" wait_height $R 3 90

# wait_voting: until validator 0 has voted in the current height (prevote or
# precommit step), so the stop lands after votes were signed and persisted.
wait_voting() {
  local end=$(( $(date +%s) + 30 )) s
  while [ "$(date +%s)" -lt "$end" ]; do
    s=$(curl -s -m 1 -X POST -H 'content-type: application/json' \
      --data '{"jsonrpc":"2.0","id":1,"method":"pq_consensusStatus","params":[]}' $R 2>/dev/null || true)
    case "$s" in *'"step":"prevote"'*|*'"step":"precommit"'*) say "stopping at $s"; return 0 ;; esac
    sleep 0.05
  done
  say "validator 0 never seen voting; stopping anyway"
}
# restart SIGNAL I... : stop validators I... together with SIGNAL, start them again
round=0
restart() {
  local sig=$1 i; shift; round=$((round+1))
  BEFORE=$(head_of $R)
  for i in "$@"; do kill "-$sig" "${PIDS[v$i]}" 2>/dev/null || true; done
  for i in "$@"; do wait "${PIDS[v$i]}" 2>/dev/null || true; unset "PIDS[v$i]"; done
  for i in "$@"; do mv "$D/v$i.log" "$D/v$i.run$round.log"; start_validator "$D" "$i" $P2P $N; done
}
progress_after() { # progress_after DESC : 3 blocks past the head before the stop, within 60 s
  check "$1: chain advances 3 blocks past $BEFORE within 60 s" wait_height $R $((BEFORE+3)) 60
}

step "all validators stopped (SIGINT) mid-height, restarted"
wait_voting; restart INT 0 1 2 3 4 5 6; progress_after "after stopping all"
step "all validators killed (SIGKILL) mid-height, restarted"
wait_voting; restart KILL 0 1 2 3 4 5 6; progress_after "after killing all"
step "again, all validators killed mid-height"
wait_voting; restart KILL 0 1 2 3 4 5 6; progress_after "after killing all again"
step "2 validators killed mid-height (5/7 keep the quorum), restarted"
wait_voting; restart KILL 1 2; progress_after "after killing 2"
step "quorum minus one killed mid-height (3 of 7), restarted"
wait_voting; restart KILL 0 3 5; progress_after "after killing 3"

step "all validators on one chain"
sleep 6
h=$(( $(head_of $R) - 1 )); ref=$(hash_at $R "$h")
for ((i=1; i<N; i++)); do
  expect_eq "validator $i block $h hash" "$(hash_at "http://127.0.0.1:$((HTTPBASE+i))" "$h")" "$ref"
done
say "votes re-sent from the persisted sign state: $(cat "$D"/*.log | grep -cE 're-announcing vote|re-sending vote' || true)"
say "refused signatures (expected after restarts): $(cat "$D"/*.log | grep -c 'refusing to sign' || true)"
say "blocks committed after a round change (validator 0): $(cat "$D"/v0*.log | grep -c 'committed block.*round=[1-9]' || true)"
expect_eq "EQUIVOCATION (double-sign) reports" "$(cat "$D"/*.log | grep -c EQUIVOCATION || true)" 0
save_logs; finish
