#!/usr/bin/env bash
# 03 · M1 end-to-end with real binaries: single validator, 5 s blocks,
#      native coin transfer signed with SLH-DSA-128s, fees, restart persistence, overdraft.
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; R=http://127.0.0.1:18601; W=$BIN/pqwallet

step "create devnet (1 validator, 2 funded accounts, 5 s blocks) and start the validator"
devnet "$D" 1 2 5
K0=$(ls "$D"/keystore/UTC* | head -1); K1=$(ls "$D"/keystore/UTC* | tail -1)
A1=$($W address --key "$K1"); VAL=$(python3 -c "import json;print(json.load(open('$D/genesis.json'))['validators'][0]['address'])")
node_start v0 --datadir "$D/v0" --genesis "$D/genesis.json" --validator-key "$(ls "$D"/validator0/UTC*)" \
  --password-file "$D/password.txt" --nodekey "$D/validator0/nodekey" --p2p none --http 127.0.0.1:18601
check "chain reaches height 3" wait_height $R 3 40

step "block interval"
t1=$(rpc $R eth_getBlockByNumber '["0x2",false]' | jget 'int(d["timestamp"],16)')
t2=$(rpc $R eth_getBlockByNumber '["0x3",false]' | jget 'int(d["timestamp"],16)')
expect_eq "seconds between block 2 and 3" "$((t2-t1))" 5
run rpc $R pq_chainInfo

step "transfer 12.5 PQC signed with SLH-DSA-SHAKE-128s"
run "$W" transfer --rpc $R --key "$K0" --password-file "$D/password.txt" --to "$A1" --value 12.5 --wait
expect_eq "recipient balance" "$($W balance --rpc $R "$A1" | cut -d' ' -f1)" "1000012.5"
# M6: the proposer takes 10% + a 5% bonus scaled by parent signers (1/1 here) = 15% of 0.000024
expect_eq "proposer earned 15% of the fee right away (M6)" "$($W balance --rpc $R "$VAL" | cut -d' ' -f1)" "0.0000036"
expect_eq "the other 85% waits in the fee pool for the epoch settlement" "$($W balance --rpc $R 0x000000000000000000000000000000000000fA02 | cut -d' ' -f1)" "0.0000204"

step "restart: head and state persist"
h=$(head_of $R); node_stop v0
node_start v0 --datadir "$D/v0" --genesis "$D/genesis.json" --validator-key "$(ls "$D"/validator0/UTC*)" \
  --password-file "$D/password.txt" --nodekey "$D/validator0/nodekey" --p2p none --http 127.0.0.1:18601
check "chain continues after restart beyond height $h" wait_height $R $((h+1)) 30
expect_eq "recipient balance after restart" "$($W balance --rpc $R "$A1" | cut -d' ' -f1)" "1000012.5"

step "overdraft is rejected"
check "transfer of 2,000,000 PQC refused by the node" bash -c "! '$W' transfer --rpc $R --key '$K1' --password-file '$D/password.txt' --to '$VAL' --value 2000000"
expect_eq "node warnings/errors" "$(warn_errors)" 0
save_logs; finish
