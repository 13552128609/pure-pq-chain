#!/usr/bin/env bash
# 08 · M5 JS SDK: rebuild the WASM core, then drive a live node with ethers v6 +
#      PQWallet (native transfer, ContractFactory deploy, contract calls, events,
#      revert reasons, SLH-DSA signature made in JS verified on chain).
. "$(dirname "$0")/lib.sh"
machine_info; build
D=$WORK/$NAME; R=http://127.0.0.1:18650

step "build pqchain.wasm from the node's Go code"
check "GOOS=js GOARCH=wasm build" bash -c "cd '$ROOT' && GOOS=js GOARCH=wasm go build -trimpath -ldflags='-s -w' -o sdk/js/pqchain.wasm ./cmd/pqwasm"
say "wasm size: $(du -h "$ROOT/sdk/js/pqchain.wasm" | cut -f1)"
if [ ! -d "$ROOT/sdk/js/node_modules/ethers" ]; then
  run bash -c "cd '$ROOT/sdk/js' && npm install --no-audit --no-fund --registry=${NPM_REGISTRY:-https://registry.npmmirror.com}"
fi
say "node $(node --version), ethers $(node -p "require('$ROOT/sdk/js/node_modules/ethers/package.json').version")"

step "single validator, 2 s blocks"
devnet "$D" 1 1 2
node_start v0 --datadir "$D/v0" --genesis "$D/genesis.json" --validator-key "$(ls "$D"/validator0/UTC*)" \
  --password-file "$D/password.txt" --nodekey "$D/validator0/nodekey" --p2p none --http 127.0.0.1:18650
check "chain reaches height 2" wait_height $R 2 30

step "SDK end-to-end (sdk/js/test/sdk.test.js)"
set +e
(cd "$ROOT/sdk/js" && PQ_RPC=$R PQ_KEYSTORE=$(ls "$D"/keystore/UTC*) PQ_PASSWORD=$(cat "$D/password.txt") node test/sdk.test.js 2>&1) | tee -a "$LOG"
rc=${PIPESTATUS[0]}
set -e
expect_eq "sdk.test.js exit status" "$rc" 0
check "all SDK checks passed" grep -q "ALL SDK TESTS PASSED" "$LOG"
save_logs; finish
