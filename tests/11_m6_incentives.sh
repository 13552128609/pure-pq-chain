#!/usr/bin/env bash
# 11 · M6 validator incentives on a live 4-validator network
#      (bond 100 PQC, 1 PQC minted per epoch, epoch = 20 blocks of 1 s):
#      fee pool + epoch settlement, a validator that goes offline is paid in
#      proportion to its participation (the rest is burned), double-sign
#      evidence slashes 10% of the bond and jails.
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; W=$BIN/pqwallet; HTTPBASE=18680; R=http://127.0.0.1:18680
# devnet with reward parameters
rm -rf "$D"; run "$W" devnet --out "$D" --validators 4 --accounts 1 --period 1 --epoch 20 --bond 100 --epoch-reward 1 >/dev/null
EL=20
K=$(ls "$D"/keystore/UTC*); PW=$D/password.txt
read -r -a VADDR <<< "$(python3 -c "import json;print(' '.join(v['address'] for v in json.load(open('$D/genesis.json'))['validators']))")"
st() { "$W" validator-status --rpc $R --json; }
reward_of() { st | jget "[x for x in d['validators'] if x['address'].lower()=='${1,,}'][0]['lastEpochReward']"; }
bond_of()   { st | jget "[x for x in d['validators'] if x['address'].lower()=='${1,,}'][0]['bond']"; }
fees() { for i in 1 2 3; do "$W" transfer --rpc $R --key "$K" --password-file "$PW" --to 0x00000000000000000000000000000000000000ee --value 0.01 >/dev/null; done; }

step "start 4 bonded validators"
start_validators "$D" 4 31800
check "chain reaches height 2" wait_height $R 2 40
expect_eq "bond of validator 0 (PQC wei)" "$(bond_of "${VADDR[0]}")" "100000000000000000000"
fees

step "wait until the 4 validators form a full mesh"
mesh() { local i; for i in 0 1 2 3; do [ "$(grep -c 'peer connected.*trusted' "$D/v$i.log")" -ge 3 ] || return 1; done; }
for k in $(seq 1 30); do mesh && break; sleep 1; done
check "every validator has 3 trusted links" mesh
# Epoch 0 includes start-up (validators joining one by one), so the
# "everyone participated" check uses the first epoch that starts afterwards.
E1=$(( $(head_of $R) / EL + 1 ))
say "first full epoch after start-up: $E1 (blocks $((E1*EL+1))..$(((E1+1)*EL)))"

step "epoch $E1: everybody participates"
fees
check "chain passes the end of epoch $E1" wait_height $R $(((E1+1)*EL+1)) 120
run "$W" validator-status --rpc $R
for i in 0 1 2 3; do r=$(reward_of "${VADDR[$i]}"); expect_ge "validator $i reward for epoch $E1 > 0 (wei / 1e9)" "$((${r:-0} / 1000000000))" 1; done

E2=$((E1+1))
step "epoch $E2: validator 3 goes offline for ~6 blocks"
fees
node_stop v3
h=$(head_of $R); check "chain continues with 3/4 (to height $((h+6)))" wait_height $R $((h+6)) 60
start_validator "$D" 3 31800 4
check "chain passes the end of epoch $E2" wait_height $R $(((E2+1)*EL+1)) 120
run "$W" validator-status --rpc $R
r3=$(reward_of "${VADDR[3]}"); r0=$(reward_of "${VADDR[0]}")
expect_ge "validator 0 still paid in full for epoch $E2 (wei / 1e9)" "$((${r0:-0} / 1000000000))" 1
expect_ge "offline validator 3 still paid for the blocks it signed (wei / 1e9)" "$((${r3:-0} / 1000000000))" 1
# linear pay: the share is reduced by the missed blocks (r3 < r0)
expect_ge "offline validator 3 paid less than a full share (r0 - r3, wei / 1e9)" "$(( (${r0:-0} - ${r3:-0}) / 1000000000 ))" 1
expect_ge "burned total > 0 (the unearned part is burned, wei / 1e9)" "$(( $(st | jget 'int(d["burnedTotal"],16)') / 1000000000 ))" 1

step "validator 2 double-signs; anyone submits the evidence"
h=$(head_of $R)
run bash -c "cd '$ROOT' && go run ./tests/tools/doublesign --key '$(ls "$D"/validator2/UTC*)' --password-file '$PW' --chainid 7777 --height $((h-1)) --out '$D/evidence.json'"
run "$W" evidence-submit --rpc $R --file "$D/evidence.json" --key "$K" --password-file "$PW"
expect_eq "validator 2 bond after a 10% slash" "$(bond_of "${VADDR[2]}")" "90000000000000000000"
check "validator 2 is jailed" bash -c "'$W' validator-status --rpc $R | grep -q JAILED"
# Resubmitting is accepted by the pool but the block builder drops it ("already processed").
timeout 15 "$W" evidence-submit --rpc $R --file "$D/evidence.json" --key "$K" --password-file "$PW" >>"$LOG" 2>&1 || say "duplicate evidence was not included (expected)"
expect_eq "the same evidence again does not slash twice" "$(bond_of "${VADDR[2]}")" "90000000000000000000"
e=$(st | jget 'd["epoch"]'); end=$(( (e + 1) * EL + 1 ))
check "chain passes the end of epoch $e (block $end)" wait_height $R $end 120
run "$W" validator-status --rpc $R
expect_eq "jailed validator 2 gets no reward although it kept signing" "$(reward_of "${VADDR[2]}")" "0"
r=$(reward_of "${VADDR[1]}"); expect_ge "validator 1 paid for epoch $e (wei / 1e9)" "$((${r:-0} / 1000000000))" 1
h=$(( $(head_of $R) - 1 ))
for i in 1 2 3; do expect_eq "validator $i agrees on block $h" "$(hash_at "http://127.0.0.1:$((HTTPBASE+i))" "$h")" "$(hash_at $R "$h")"; done
expect_eq "EQUIVOCATION detected by the engine (the tool signs outside the network)" "$(cat "$D"/*.log | grep -c EQUIVOCATION || true)" 0
save_logs; finish
