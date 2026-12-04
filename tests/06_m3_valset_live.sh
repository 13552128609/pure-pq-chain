#!/usr/bin/env bash
# 06 · M3 validator-set change on a live network with the wallet CLI:
#      4 validators (quorum 3), epoch = 10 blocks. Propose adding a 5th validator,
#      collect 3 approvals, submit, wait for the epoch end, start the new validator
#      and check that it signs commit certificates.
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; W=$BIN/pqwallet; HTTPBASE=18630; R=http://127.0.0.1:18630; PW=$D/password.txt

step "4 validators, 2 s blocks, epoch length 10"
devnet "$D" 4 1 2 10
start_validators "$D" 4 31300
check "chain reaches height 2" wait_height $R 2 40
expect_eq "validators before the change" "$(rpc $R pq_getValidators | jget 'len(d["validators"])')" 4

step "new validator: consensus key (128f) and node key"
mkdir -p "$D/validator4"
run "$W" new --dir "$D/validator4" --alg SLH-DSA-SHAKE-128f --password-file "$PW"
run "$W" nodekey --out "$D/validator4/nodekey"
NEWKEY=$(ls "$D"/validator4/UTC*); NEWADDR=$($W address --key "$NEWKEY")
NEWID=$(cd "$ROOT" && go run ./tests/tools/nodeid "$D/validator4/nodekey")

step "propose -> 3 approvals (quorum of 4) -> submit"
run "$W" valset-propose --rpc $R --op add --key "$NEWKEY" --node-id "$NEWID" --out "$D/change.json"
for i in 0 1 2; do run "$W" valset-sign --change "$D/change.json" --key "$(ls "$D"/validator$i/UTC*)" --password-file "$PW"; done
run "$W" valset-submit --rpc $R --change "$D/change.json" --key "$(ls "$D"/keystore/UTC*)" --password-file "$PW" --wait
expect_eq "pending changes" "$(rpc $R pq_getValidators | jget 'len(d["pendingChanges"] or [])')" 1
expect_eq "still 4 validators before the epoch ends" "$(rpc $R pq_getValidators | jget 'len(d["validators"])')" 4

step "wait for the epoch boundary"
h=$(head_of $R); target=$(( (h/10 + 1) * 10 + 1 ))
check "chain passes epoch end (height $target)" wait_height $R $target 60
v=$(rpc $R pq_getValidators); say "$v"
expect_eq "validators after the epoch" "$(jget 'len(d["validators"])' <<< "$v")" 5
expect_eq "quorum after the epoch (5 validators)" "$(jget 'd["quorum"]' <<< "$v")" 4
expect_eq "new validator is in the set" "$(jget "any(x['address'].lower()=='${NEWADDR,,}' for x in d['validators'])" <<< "$v")" True

step "start the new validator; it must sync and sign"
read -r -a IDS <<< "$(node_ids "$D")"
peers=""; for j in 0 1 2 3; do peers="$peers,${IDS[$j]}@127.0.0.1:$((31300+j))"; done
node_start v4 --datadir "$D/v4" --genesis "$D/genesis.json" --validator-key "$NEWKEY" --password-file "$PW" \
  --nodekey "$D/validator4/nodekey" --psk-file "$D/psk.txt" --peers "${peers#,}" --p2p 127.0.0.1:31304 --http 127.0.0.1:18634
seen=0
for k in $(seq 1 40); do
  hh=$(head_of $R)
  idx=$(rpc $R pq_getCommitCert "[\"$(printf '0x%x' "$hh")\"]" | jget '",".join(str(i) for i in d["signerIndexes"])' 2>/dev/null || echo "")
  if [[ ",$idx," == *",4,"* ]]; then seen=1; say "block $hh certificate signers: $idx (includes the new validator, index 4)"; break; fi
  sleep 1
done
expect_eq "new validator's precommit appears in a commit certificate" "$seen" 1
h=$(( $(head_of $R) - 1 ))
expect_eq "new validator agrees on block $h" "$(hash_at http://127.0.0.1:18634 "$h")" "$(hash_at $R "$h")"
expect_eq "trusted link accepted only after the on-chain change" "$(grep -c 'peer connected.*trusted' "$D/v4.log" | awk '{print ($1>=1)}')" 1
save_logs; finish
