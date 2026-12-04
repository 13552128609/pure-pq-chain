#!/usr/bin/env bash
# 10 · Storage: measure how many bytes each block and each transaction add to a
#      validator's database (tests/tools/dbstat), and check the archive /
#      pruned storage-mode flags.
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; W=$BIN/pqwallet; HTTPBASE=18670; R=http://127.0.0.1:18670

step "storage-mode flags"
devnet "$D" 4 1 2
G=$D/genesis.json
out=$("$BIN/pqnode" --datadir "$D/x" --genesis "$G" --mode pruned --history-blocks 100 --p2p none --http "" 2>&1 || true); say "$out"
check "pruned mode below the minimum (1024 blocks) is refused" grep -q "must keep at least 1024 blocks" <<< "$out"
out=$("$BIN/pqnode" --datadir "$D/x" --genesis "$G" --mode bogus --p2p none --http "" 2>&1 || true)
check "unknown --mode is refused" grep -q "must be archive or pruned" <<< "$out"

step "4 validators (archive) + 1 pruned node, 2 s blocks, ~40 blocks with 10 transfers"
start_validators "$D" 4 31700
node_start pruned --datadir "$D/pruned" --genesis "$G" --mode pruned --history-days 90 --peers 127.0.0.1:31700 --p2p 127.0.0.1:31710 --http ""
check "chain reaches height 3" wait_height $R 3 40
K=$(ls "$D"/keystore/UTC*)
for i in $(seq 1 10); do "$W" transfer --rpc $R --key "$K" --password-file "$D/password.txt" --to 0x00000000000000000000000000000000000000dd --value 0.1 >/dev/null; done
check "chain reaches height 40" wait_height $R 40 120
check "pruned node logs its mode (90 days = 3,888,000 blocks at 2 s)" grep -q "pruned (keeps newest 3888000 blocks)" "$D/pruned.log"
expect_eq "seal is pruned from committed blocks (RPC shows null)" "$(rpc $R eth_getBlockByNumber '["0x5",false]' | jget 'd["seal"]')" "None"
blocks=$(head_of $R)
node_stop v0
step "measure validator 0's database"
cp -r "$D/v0/chaindata" "$D/v0-copy"
run bash -c "cd '$ROOT' && go run ./tests/tools/dbstat '$D/v0-copy'"
bb=$(grep '^blocks' "$LOG" | tail -1 | awk '{print $(NF-1)}')
nb=$(grep '^blocks' "$LOG" | tail -1 | awk '{print $(NF-3)}')
txb=$((10 * 7935))
per=$(( (bb - txb) / nb ))
say "blocks category: $bb bytes for $nb blocks incl. 10 transfers (~$txb bytes of tx bodies)"
say "=> empty block on disk ~ $per bytes (before this optimisation: 17,030 bytes)"
expect_le "bytes per empty block" "$per" 400
save_logs; finish
