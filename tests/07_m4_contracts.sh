#!/usr/bin/env bash
# 07 · M4 EVM / Solidity / ERC-20 on a live 4-validator network, using only the wallet CLI.
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; W=$BIN/pqwallet; HTTPBASE=18640; R=http://127.0.0.1:18640
devnet "$D" 4 1 5
start_validators "$D" 4 31400
check "chain reaches height 2" wait_height $R 2 40
K=$(ls "$D"/keystore/UTC*); ME=$($W address --key "$K"); P=(--rpc $R --key "$K" --password-file "$D/password.txt")
BOB=0x00000000000000000000000000000000000000bb

step "deploy an ERC-20 (QSD, 1,000,000 supply)"
out=$(run "$W" token deploy "${P[@]}" --name "Quantum Safe Dollar" --symbol QSD --supply 1000000)
TOK=$(grep -o 'token: 0x[0-9a-fA-F]*' <<< "$out" | cut -d' ' -f2)
check "token address returned" test -n "$TOK"
run "$W" token info --rpc $R --token "$TOK"
expect_eq "symbol" "$($W token info --rpc $R --token "$TOK" | awk '/symbol/{print $2}')" "QSD"

step "transfer 250.5 QSD"
run "$W" token transfer "${P[@]}" --token "$TOK" --to $BOB --amount 250.5
expect_eq "Bob's balance" "$($W token balance --rpc $R --token "$TOK" $BOB)" "250.5 QSD"
expect_eq "sender balance" "$($W token balance --rpc $R --token "$TOK" "$ME")" "999749.5 QSD"

step "overdraft: revert reason reported before sending"
out=$("$W" token transfer "${P[@]}" --token "$TOK" --to $BOB --amount 9999999 2>&1 || true); say "$out"
check "revert reason is 'ERC20: insufficient balance'" grep -q "insufficient balance" <<< "$out"

step "TokenFactory: issue GLD without writing Solidity"
F=$(run "$W" token factory "${P[@]}" | grep -o 'factory: 0x[0-9a-fA-F]*' | cut -d' ' -f2)
G=$(run "$W" token create "${P[@]}" --factory "$F" --name Gold --symbol GLD --supply 777 | grep -o 'token: 0x[0-9a-fA-F]*' | cut -d' ' -f2)
expect_eq "GLD balance of the creator" "$($W token balance --rpc $R --token "$G" "$ME")" "777 GLD"

step "generic deploy of a solc artifact; eth_getCode / eth_getLogs"
run "$W" deploy "${P[@]}" --artifact "$ROOT/contracts/build/PQVerifyDemo.json"
expect_ge "eth_getCode size of the token (bytes)" "$(rpc $R eth_getCode "[\"$TOK\",\"latest\"]" | jget '(len(d)-2)//2')" 1000
expect_eq "Transfer events of QSD (mint + transfer)" "$(rpc $R eth_getLogs "[{\"fromBlock\":\"0x0\",\"address\":\"$TOK\"}]" | jget 'len(d)')" 2

step "ecrecover is disabled at the protocol level"
expect_eq "eth_call to the ecrecover precompile (0x01) returns empty" "$(rpc $R eth_call '[{"to":"0x0000000000000000000000000000000000000001","data":"0x00"},"latest"]')" '"0x"'
expect_eq "node warnings/errors" "$(warn_errors)" 0
save_logs; finish
