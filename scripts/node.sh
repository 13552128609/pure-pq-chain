#!/usr/bin/env bash
# Run one PQ-Chain node (validator or full node) of a real network: testnet or
# mainnet. Each operator runs this on their own machine with their own keys.
# For a local multi-node devnet use scripts/devnet.sh instead.
#
#   ./scripts/node.sh [-c node.env] start     start in the background
#   ./scripts/node.sh [-c node.env] run       run in the foreground (for systemd / docker)
#   ./scripts/node.sh [-c node.env] stop
#   ./scripts/node.sh [-c node.env] status
#   ./scripts/node.sh [-c node.env] logs      follow the log
#   ./scripts/node.sh [-c node.env] attach    JavaScript console over IPC (admin_* included)
#
# Settings come from the env file (default ./node.env); copy and edit
# networks/<network>/node.env.example. Required: NETWORK, GENESIS, DATADIR.
# Validators also need VALIDATOR_KEY and PASSWORD_FILE (and usually PSK_FILE).
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
CONF=./node.env
if [ "${1:-}" = "-c" ]; then CONF=$2; shift 2; fi
[ -f "$CONF" ] || { echo "config $CONF not found (copy networks/<network>/node.env.example)" >&2; exit 1; }
# shellcheck disable=SC1090
source "$CONF"

: "${NETWORK:?set NETWORK (devnet, testnet or mainnet) in $CONF}"
: "${GENESIS:?set GENESIS in $CONF}"
: "${DATADIR:?set DATADIR in $CONF}"
PQNODE=${PQNODE:-$ROOT/bin/pqnode}
MODE=${MODE:-archive}
P2P=${P2P:-0.0.0.0:30333}
HTTP=${HTTP:-127.0.0.1:8545}
LOG=${LOG:-$DATADIR/pqnode.log}
IPC=${IPC:-$DATADIR/pqnode.ipc}   # unix socket paths must stay under 100 bytes
PIDFILE=$DATADIR/pqnode.pid

args() {
  local a=(--network "$NETWORK" --genesis "$GENESIS" --datadir "$DATADIR" --mode "$MODE" --p2p "$P2P" --http "$HTTP")
  [ -n "${VALIDATOR_KEY:-}" ] && a+=(--validator-key "$VALIDATOR_KEY" --password-file "${PASSWORD_FILE:?validators need PASSWORD_FILE}")
  a+=(--ipcpath "$IPC")
  [ -n "${NODEKEY:-}" ] && a+=(--nodekey "$NODEKEY")
  [ -n "${PSK_FILE:-}" ] && a+=(--psk-file "$PSK_FILE")
  [ -n "${PEERS:-}" ] && a+=(--peers "$PEERS")
  [ -n "${HISTORY_DAYS:-}" ] && a+=(--history-days "$HISTORY_DAYS")
  [ -n "${RPC_RATE:-}" ] && a+=(--rpc-rate "$RPC_RATE")
  # shellcheck disable=SC2206
  [ -n "${EXTRA_ARGS:-}" ] && a+=($EXTRA_ARGS)
  printf '%s\n' "${a[@]}"
}

running() { [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; }

check() {
  [ -x "$PQNODE" ] || { echo "$PQNODE not found; build it: go build -o bin/ ./cmd/pqnode ./cmd/pqwallet" >&2; exit 1; }
  [ -f "$GENESIS" ] || { echo "genesis $GENESIS not found" >&2; exit 1; }
  if [ -n "${VALIDATOR_KEY:-}" ]; then
    for f in "$VALIDATOR_KEY" "$PASSWORD_FILE"; do [ -f "$f" ] || { echo "$f not found" >&2; exit 1; }; done
    [ "$(stat -c %a "$PASSWORD_FILE")" = 600 ] || echo "warning: $PASSWORD_FILE should be mode 600" >&2
  fi
  if [ "$NETWORK" = mainnet ] && [[ "$HTTP" != 127.0.0.1:* && "$HTTP" != localhost:* && -n "$HTTP" && -n "${VALIDATOR_KEY:-}" ]]; then
    echo "refusing: a mainnet validator must not expose HTTP RPC ($HTTP); use a separate full node for public RPC" >&2; exit 1
  fi
  [ "${#IPC}" -le 100 ] || { echo "IPC path is ${#IPC} bytes (max 100): set IPC=/short/path.ipc in $CONF" >&2; exit 1; }
  mkdir -p "$DATADIR"; chmod 700 "$DATADIR"
}

case "${1:-}" in
  run)
    check; mapfile -t A < <(args)
    exec "$PQNODE" "${A[@]}" ;;
  start)
    check
    if running; then echo "already running (pid $(cat "$PIDFILE"))"; exit 0; fi
    mapfile -t A < <(args)
    setsid "$PQNODE" "${A[@]}" >>"$LOG" 2>&1 < /dev/null &
    echo $! > "$PIDFILE"
    sleep 2
    if ! running; then echo "pqnode exited; last log lines:" >&2; tail -5 "$LOG" >&2; exit 1; fi
    echo "$NETWORK node started: pid $(cat "$PIDFILE"), log $LOG"
    grep -m1 'chain loaded' "$LOG" | tail -1 || true ;;
  stop)
    if running; then
      kill "$(cat "$PIDFILE")"
      for _ in $(seq 1 30); do running || break; sleep 0.5; done
      running && { echo "still running, sending SIGKILL" >&2; kill -9 "$(cat "$PIDFILE")"; }
      echo stopped
    else echo "not running"; fi
    rm -f "$PIDFILE" ;;
  status)
    if running; then echo "running (pid $(cat "$PIDFILE"))"; else echo "not running"; exit 1; fi
    "$PQNODE" attach --exec 'JSON.stringify({head: admin.nodeInfo.head, peers: admin.nodeInfo.peerCount, network: pq.chainInfo.network, consensus: pq.consensusStatus})' "$IPC" ;;
  logs) tail -f "$LOG" ;;
  attach) exec "$PQNODE" attach "$IPC" ;;
  *) sed -n '2,15p' "$0"; exit 2 ;;
esac
