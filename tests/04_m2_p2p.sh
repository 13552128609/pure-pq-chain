#!/usr/bin/env bash
# 04 · M2 P2P with real binaries: 2 validators (PSK-encrypted trusted links, round robin),
#      a sentry, a public follower with RPC, and an intruder holding the wrong PSK.
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; W=$BIN/pqwallet; RF=http://127.0.0.1:18611; RV=http://127.0.0.1:18612

step "devnet: 2 validators, 3 s blocks; sentry and intruder node keys; a wrong PSK"
devnet "$D" 2 1 3
run "$W" nodekey --out "$D/sentry.nodekey"
"$W" nodekey --out "$D/intruder.nodekey" >/dev/null; "$W" psk --out "$D/wrong-psk.txt" >/dev/null
SN=$(cd "$ROOT" && go run ./tests/tools/nodeid "$D/sentry.nodekey")
read -r -a IDS <<< "$(node_ids "$D")"
say "validator node ids: ${IDS[*]}; sentry: $SN"

node_start v0 --datadir "$D/v0" --genesis "$D/genesis.json" --validator-key "$(ls "$D"/validator0/UTC*)" \
  --password-file "$D/password.txt" --nodekey "$D/validator0/nodekey" --psk-file "$D/psk.txt" \
  --trusted-ids "$SN" --p2p 127.0.0.1:31100 --http 127.0.0.1:18612
node_start v1 --datadir "$D/v1" --genesis "$D/genesis.json" --validator-key "$(ls "$D"/validator1/UTC*)" \
  --password-file "$D/password.txt" --nodekey "$D/validator1/nodekey" --psk-file "$D/psk.txt" \
  --peers "${IDS[0]}@127.0.0.1:31100" --p2p 127.0.0.1:31101 --http ""
node_start sentry --datadir "$D/sentry" --genesis "$D/genesis.json" --nodekey "$D/sentry.nodekey" --psk-file "$D/psk.txt" \
  --peers "${IDS[0]}@127.0.0.1:31100" --p2p 127.0.0.1:31102 --http ""
node_start follower --datadir "$D/follower" --genesis "$D/genesis.json" --peers 127.0.0.1:31102 \
  --p2p 127.0.0.1:31103 --http 127.0.0.1:18611
node_start intruder --datadir "$D/intruder" --genesis "$D/genesis.json" --nodekey "$D/intruder.nodekey" \
  --psk-file "$D/wrong-psk.txt" --peers "${IDS[0]}@127.0.0.1:31100" --p2p none --http ""

check "follower (public link via sentry only) syncs to height 4" wait_height $RF 4 60

step "transaction submitted at the follower travels follower -> sentry -> validator"
run "$W" transfer --rpc $RF --key "$(ls "$D"/keystore/UTC*)" --password-file "$D/password.txt" \
  --to 0x00000000000000000000000000000000000000bb --value 7.25 --wait
expect_eq "balance seen by the validator's RPC" "$($W balance --rpc $RV 0x00000000000000000000000000000000000000bb | cut -d' ' -f1)" "7.25"

step "link types and the intruder"
sleep 3
expect_ge "validator 0 has trusted (PSK) links" "$(count_log "$D/v0.log" 'peer connected.*trusted')" 2
expect_ge "follower has a public link" "$(count_log "$D/follower.log" 'peer connected.*public')" 1
expect_eq "intruder connections (wrong PSK)" "$(count_log "$D/intruder.log" 'peer connected')" 0
h=$(head_of $RF)
expect_eq "follower and validator agree on block $h" "$(hash_at $RF "$h")" "$(hash_at $RV "$h")"
expect_ge "validator 1 committed blocks via BFT" "$(grep -h 'committed block' "$D/v1.log" | wc -l)" 1
expect_eq "node warnings/errors" "$(warn_errors)" 0
save_logs; finish
