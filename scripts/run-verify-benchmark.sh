#!/bin/sh
set -eu

ANVIL_HOST="${ANVIL_HOST:-127.0.0.1}"
ANVIL_PORT="${ANVIL_PORT:-8545}"
SERVER_PORT="${SERVER_PORT:-8080}"
MIN_BLOCKS="${MIN_BLOCKS:-7}"

ANVIL_PID=""
SERVER_PID=""

cleanup() {
  [ -n "$SERVER_PID" ] && kill "$SERVER_PID" 2>/dev/null || true
  [ -n "$ANVIL_PID" ] && kill "$ANVIL_PID" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

echo "==> starting anvil"
anvil --silent --host "$ANVIL_HOST" --port "$ANVIL_PORT" &
ANVIL_PID=$!

echo "==> waiting for anvil RPC"
i=0
while [ "$i" -lt 100 ]; do
  if cast rpc --rpc-url "http://$ANVIL_HOST:$ANVIL_PORT" eth_blockNumber >/dev/null 2>&1; then
    break
  fi
  i=$((i+1))
  sleep 0.1
done

# Mine a few more than needed so the server can fill its 7-block cache.
echo "==> mining $((MIN_BLOCKS + 3)) blocks"
cast rpc --rpc-url "http://$ANVIL_HOST:$ANVIL_PORT" anvil_mine "$((MIN_BLOCKS + 3))" >/dev/null

echo "==> starting server"
# Legacy benchmark: the same codes are re-sent, so the replay check (added
# for R1/R2) is switched off to keep the original measurement.
REPLAY_CHECK=0 ETH_RPC_URL="http://$ANVIL_HOST:$ANVIL_PORT" botp &
SERVER_PID=$!

echo "==> running verify benchmark"
benchmark-verify \
  -url "http://127.0.0.1:$SERVER_PORT/verify" \
  -blocks-url "http://127.0.0.1:$SERVER_PORT/blocks" \
  -server-pid "$SERVER_PID" \
  -min-blocks "$MIN_BLOCKS" \
  "$@"
