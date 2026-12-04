#!/usr/bin/env bash
# Shared helpers for PQ-Chain test scripts. Source it: . "$(dirname "$0")/lib.sh"
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN=$ROOT/bin
TESTS=$ROOT/tests
WORK=${PQ_WORK:-$TESTS/.work}
EVIDENCE=${PQ_EVIDENCE:-$TESTS/evidence/latest}
NAME=$(basename "$0" .sh)
LOG=$EVIDENCE/$NAME.log
FAILS=0
export GOPROXY=${GOPROXY:-https://goproxy.cn,direct}

mkdir -p "$WORK" "$EVIDENCE"
: > "$LOG"

ts()   { date '+%H:%M:%S'; }
say()  { echo "[$(ts)] $*" | tee -a "$LOG"; }
step() { echo | tee -a "$LOG"; echo "[$(ts)] ===== $* =====" | tee -a "$LOG"; }
# run CMD... : echo the command, tee its output into the evidence log
run()  { echo "[$(ts)] \$ $*" | tee -a "$LOG"; "$@" 2>&1 | tee -a "$LOG"; return "${PIPESTATUS[0]}"; }

pass() { echo "[$(ts)] PASS: $*" | tee -a "$LOG"; }
fail() { echo "[$(ts)] FAIL: $*" | tee -a "$LOG"; FAILS=$((FAILS+1)); }
check() { # check "description" CMD... (exit status decides; output goes to the log)
  local d=$1; shift
  if "$@" >>"$LOG" 2>&1; then pass "$d"; else fail "$d"; fi
}
expect_eq() { if [ "$2" == "$3" ]; then pass "$1 ($2)"; else fail "$1: got '$2', want '$3'"; fi; }
expect_ge() { if [ "$2" -ge "$3" ]; then pass "$1 ($2 >= $3)"; else fail "$1: got $2, want >= $3"; fi; }
expect_le() { if [ "$2" -le "$3" ]; then pass "$1 ($2 <= $3)"; else fail "$1: got $2, want <= $3"; fi; }

finish() {
  echo | tee -a "$LOG"
  if [ "$FAILS" -eq 0 ]; then say "RESULT: $NAME PASSED"; else say "RESULT: $NAME FAILED ($FAILS failed checks)"; fi
  exit "$FAILS"
}

build() {
  say "git commit $(git -C "$ROOT" rev-parse --short HEAD)$(git -C "$ROOT" diff --quiet || echo ' (+ uncommitted changes)')"
  (cd "$ROOT" && go build -o bin/ ./cmd/...) >>"$LOG" 2>&1
}

machine_info() {
  say "machine: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2 | xargs), $(nproc) CPUs, $(go version | cut -d' ' -f3), $(uname -sr)"
}

# ---- JSON-RPC -------------------------------------------------------------
# rpc URL METHOD 'JSON-params' -> .result (or .error) as JSON
rpc() {
  curl -s -X POST -H 'content-type: application/json' \
    --data "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$2\",\"params\":${3:-[]}}" "$1" |
    python3 -c 'import json,sys; r=json.load(sys.stdin); print(json.dumps(r.get("result", r.get("error"))))'
}
jget() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; } # jget 'd["x"]'
head_of() { rpc "$1" eth_blockNumber | jget 'int(d,16)'; }
hash_at() { rpc "$1" eth_getBlockByNumber "[\"$(printf '0x%x' "$2")\",false]" | jget 'd["hash"]'; }
wait_height() { # wait_height URL H TIMEOUT_S
  local end=$(( $(date +%s) + $3 )) h
  while [ "$(date +%s)" -lt "$end" ]; do
    h=$(head_of "$1" 2>/dev/null || echo 0)
    [ "${h:-0}" -ge "$2" ] && return 0
    sleep 1
  done
  return 1
}

# ---- node processes ---------------------------------------------------------
declare -A PIDS=()
cleanup_nodes() {
  for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill -INT "$p" 2>/dev/null || true; done
  sleep 2
  for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill -9 "$p" 2>/dev/null || true; done
}
trap cleanup_nodes EXIT

# node_start NAME pqnode-args...   (log: $D/NAME.log)
node_start() {
  local name=$1; shift
  "$BIN/pqnode" "$@" > "$D/$name.log" 2>&1 &
  PIDS[$name]=$!
}
node_stop() { kill -INT "${PIDS[$1]}" 2>/dev/null || true; sleep 2; unset "PIDS[$1]"; }
pid_of() { echo "${PIDS[$1]}"; }

# devnet DIR NVAL NACC PERIOD [EPOCH]
devnet() {
  rm -rf "$1"
  run "$BIN/pqwallet" devnet --out "$1" --validators "$2" --accounts "$3" --period "$4" --epoch "${5:-17280}" >/dev/null
}
node_ids() { python3 -c "import json;print(' '.join(v['nodeId'] for v in json.load(open('$1/genesis.json'))['validators']))"; }

# start_validator DIR I BASEPORT N : validator I on BASEPORT+I, trusted links to every other validator
start_validator() {
  local dir=$1 i=$2 base=$3 n=$4 j peers="" ids
  read -r -a ids <<< "$(node_ids "$dir")"
  for ((j=0; j<n; j++)); do [ "$j" -ne "$i" ] && peers="$peers,${ids[$j]}@127.0.0.1:$((base+j))"; done
  node_start "v$i" --datadir "$dir/v$i" --genesis "$dir/genesis.json" \
    --validator-key "$(ls "$dir"/validator$i/UTC*)" --password-file "$dir/password.txt" \
    --nodekey "$dir/validator$i/nodekey" --psk-file "$dir/psk.txt" \
    --peers "${peers#,}" --p2p "127.0.0.1:$((base+i))" --http "${HTTPBASE:+127.0.0.1:$((HTTPBASE+i))}"
}
start_validators() { local i; for ((i=0; i<$2; i++)); do start_validator "$1" "$i" "$3" "$2"; done; }

save_logs() { # copy this network's node logs into the evidence folder
  mkdir -p "$EVIDENCE/${NAME}_nodes"
  cp "$D"/*.log "$EVIDENCE/${NAME}_nodes/" 2>/dev/null || true
}
count_log() { grep -hcE "$2" "$1" 2>/dev/null || true; } # count_log FILE REGEX
warn_errors() { cat "$D"/*.log 2>/dev/null | grep -cE 'level=(WARN|ERROR)' || true; }

# start_rpc_node DIR NAME P2PPORT HTTPPORT PEERS : non-validator with JSON-RPC, public links
start_rpc_node() {
  node_start "$2" --datadir "$1/$2" --genesis "$1/genesis.json" --peers "$5" \
    --p2p "127.0.0.1:$3" --http "127.0.0.1:$4"
}

# cpu_window SECONDS NAME... : steady-state CPU% of one core per node over a fixed window
# (ps %CPU is a lifetime average and is inflated by start-up work such as keystore decryption)
cpu_window() {
  local secs=$1; shift; local n t0 t1 hz; hz=$(getconf CLK_TCK); declare -A a
  for n in "$@"; do a[$n]=$(awk '{print $14+$15}' "/proc/${PIDS[$n]}/stat"); done
  sleep "$secs"
  for n in "$@"; do
    t1=$(awk '{print $14+$15}' "/proc/${PIDS[$n]}/stat")
    say "$n: $(awk -v d=$((t1-a[$n])) -v hz="$hz" -v s="$secs" 'BEGIN{printf "%.1f", d/hz/s*100}')% of one core over ${secs}s, $(ps -o rss= -p "${PIDS[$n]}" | awk '{printf "%d MB", $1/1024}')"
  done
}
