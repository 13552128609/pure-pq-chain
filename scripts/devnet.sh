#!/usr/bin/env bash
# One-command local devnet: N validators (default 7) producing blocks on this machine.
#
#   ./scripts/devnet.sh start            build, create the devnet on first run, start all validators
#   ./scripts/devnet.sh status           height, head hash and head-certificate signers of every node
#   ./scripts/devnet.sh stop             stop all validators (chain data is kept; `start` resumes)
#   ./scripts/devnet.sh logs [i]         follow the log of validator i (default 0)
#   ./scripts/devnet.sh attach [i]       JavaScript console on validator i over IPC (eth, pq, admin ...)
#   ./scripts/devnet.sh exec [i] 'JS'    run one statement on validator i, e.g. exec 0 'admin.peers.length'
#   ./scripts/devnet.sh reset            stop and delete the devnet (keys, genesis, chain data)
#
# Settings (environment variables, read when the devnet is first created):
#   N=7  PERIOD=5  EPOCH=17280  ACCOUNTS=3  BOND=0  EPOCH_REWARD=0
#   DIR=./devnet7  P2P_BASE=30300  HTTP_BASE=8545  MODE=archive
# Validator i listens on 127.0.0.1:$((P2P_BASE+i)) for P2P and http://127.0.0.1:$((HTTP_BASE+i)) for JSON-RPC.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
N=${N:-7}
PERIOD=${PERIOD:-5}
EPOCH=${EPOCH:-17280}
ACCOUNTS=${ACCOUNTS:-3}
BOND=${BOND:-0}
EPOCH_REWARD=${EPOCH_REWARD:-0}
DIR=$(realpath -m "${DIR:-$ROOT/devnet7}")
P2P_BASE=${P2P_BASE:-30300}
HTTP_BASE=${HTTP_BASE:-8545}
MODE=${MODE:-archive}
BIN=$ROOT/bin

rpc() { # rpc URL METHOD [PARAMS]; prints null when the node is not reachable (yet)
  { curl -s -m 3 -X POST -H 'content-type: application/json' \
    --data "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$2\",\"params\":${3:-[]}}" "$1" 2>/dev/null || true; } |
    python3 -c 'import json,sys
try: print(json.dumps(json.load(sys.stdin).get("result")))
except Exception: print("null")'
}
running() { [ -f "$DIR/v$1.pid" ] && kill -0 "$(cat "$DIR/v$1.pid")" 2>/dev/null; }
count() { ls -d "$DIR"/validator* 2>/dev/null | wc -l; }

build() { # skipped when bin/ is newer than every Go source file (set BUILD=1 to force)
  if [ "${BUILD:-0}" != 1 ] && [ -x "$BIN/pqnode" ] && [ -x "$BIN/pqwallet" ] &&
     [ -z "$(find "$ROOT" -name '*.go' -newer "$BIN/pqnode" -not -path '*/tests/.work/*' -print -quit)" ]; then
    echo "binaries in $BIN are up to date"; return 0
  fi
  echo "building binaries ..."
  (cd "$ROOT" && GOPROXY=${GOPROXY:-https://goproxy.cn,direct} go build -o bin/ ./cmd/pqnode ./cmd/pqwallet)
}

create() {
  echo "creating devnet in $DIR: $N validators, ${PERIOD}s blocks, epoch $EPOCH"
  "$BIN/pqwallet" init --network devnet --out "$DIR" --validators "$N" --accounts "$ACCOUNTS" --period "$PERIOD" \
    --epoch "$EPOCH" --bond "$BOND" --epoch-reward "$EPOCH_REWARD" >"$DIR.create.log" 2>&1 ||
    { cat "$DIR.create.log"; exit 1; }
  mv "$DIR.create.log" "$DIR/create.log"
}

start() {
  build
  [ -f "$DIR/genesis.json" ] || create
  local n ids i j peers
  n=$(count)
  read -r -a ids <<< "$(python3 -c "import json;print(' '.join(v['nodeId'] for v in json.load(open('$DIR/genesis.json'))['validators']))")"
  for ((i=0; i<n; i++)); do
    if running "$i"; then echo "validator $i already running (pid $(cat "$DIR/v$i.pid"))"; continue; fi
    peers=""
    for ((j=0; j<n; j++)); do [ "$j" -ne "$i" ] && peers="$peers,${ids[$j]}@127.0.0.1:$((P2P_BASE+j))"; done
    setsid "$BIN/pqnode" --datadir "$DIR/v$i" --genesis "$DIR/genesis.json" --mode "$MODE" \
      --validator-key "$(ls "$DIR"/validator$i/UTC*)" --password-file "$DIR/password.txt" \
      --nodekey "$DIR/validator$i/nodekey" --psk-file "$DIR/psk.txt" --peers "${peers#,}" \
      --p2p "127.0.0.1:$((P2P_BASE+i))" --http "127.0.0.1:$((HTTP_BASE+i))" \
      >>"$DIR/v$i.log" 2>&1 < /dev/null &
    echo $! > "$DIR/v$i.pid"
    echo "validator $i started: pid $!, p2p 127.0.0.1:$((P2P_BASE+i)), rpc http://127.0.0.1:$((HTTP_BASE+i)), log $DIR/v$i.log"
  done
  echo "waiting for the first blocks ..."
  local end=$(( $(date +%s) + 60 + 3*PERIOD )) h
  while [ "$(date +%s)" -lt "$end" ]; do
    h=$(rpc "http://127.0.0.1:$HTTP_BASE" eth_blockNumber | python3 -c 'import json,sys;r=json.load(sys.stdin);print(int(r,16) if r else 0)')
    if [ "$h" -ge 2 ]; then status; return 0; fi
    sleep 2
  done
  echo "no blocks after $(( 60 + 3*PERIOD ))s; check the logs: $DIR/v*.log" >&2
  status
  return 1
}

status() {
  [ -f "$DIR/genesis.json" ] || { echo "no devnet in $DIR (run: $0 start)"; return 0; }
  local n i url h hash signers
  n=$(count)
  printf '%-6s %-9s %-8s %-9s %s\n' node pid height signers "head hash"
  for ((i=0; i<n; i++)); do
    url="http://127.0.0.1:$((HTTP_BASE+i))"
    if running "$i"; then
      h=$(rpc "$url" eth_blockNumber | python3 -c 'import json,sys;r=json.load(sys.stdin);print(int(r,16) if r else "-")')
      hash=$(rpc "$url" eth_getBlockByNumber '["latest",false]' | python3 -c 'import json,sys;r=json.load(sys.stdin);print(r["hash"][:18]+"…" if r else "-")')
      signers=$( [ "$h" != - ] && rpc "$url" pq_getCommitCert "[\"$(printf '0x%x' "$h")\"]" |
        python3 -c 'import json,sys;r=json.load(sys.stdin);print("%d/%s" % (len(r["signerIndexes"]), sys.argv[1]) if r else "-")' "$n" || echo -)
      printf '%-6s %-9s %-8s %-9s %s\n' "v$i" "$(cat "$DIR/v$i.pid")" "$h" "$signers" "$hash"
    else
      printf '%-6s %-9s\n' "v$i" stopped
    fi
  done
  echo "funded accounts and password: $DIR (see create.log); JSON-RPC of validator 0: http://127.0.0.1:$HTTP_BASE"
}

stop() {
  local i n pid
  n=$(count)
  for ((i=0; i<n; i++)); do
    running "$i" && kill -INT "$(cat "$DIR/v$i.pid")" && echo "stopping validator $i"
  done
  for ((i=0; i<n; i++)); do # wait up to 10 s each, then force
    [ -f "$DIR/v$i.pid" ] || continue
    pid=$(cat "$DIR/v$i.pid")
    for _ in $(seq 20); do kill -0 "$pid" 2>/dev/null || break; sleep 0.5; done
    kill -9 "$pid" 2>/dev/null || true
    rm -f "$DIR/v$i.pid"
  done
  echo "all validators stopped (data kept in $DIR)"
}

case "${1:-}" in
  start)  start ;;
  status) status ;;
  stop)   stop ;;
  logs)   tail -f "$DIR/v${2:-0}.log" ;;
  attach) exec "$BIN/pqnode" attach "$DIR/v${2:-0}/pqnode.ipc" ;;
  exec)   exec "$BIN/pqnode" attach --exec "${3:?usage: $0 exec I 'statement'}" "$DIR/v${2:-0}/pqnode.ipc" ;;
  reset)  stop; rm -rf "$DIR"; echo "deleted $DIR" ;;
  *)      sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
