#!/bin/sh
# Cache-refresh benchmark against an external light node.
#
# This is the counterpart to run-cache-benchmark.sh for the light node setup:
# instead of starting anvil locally it expects ETH_RPC_URL to point at a light
# node reachable over the network (benchmark-cache.sh starts one on a docker
# network and injects its URL).
#
# The light node cannot be mined, so unlike the anvil flow the chain advances on
# its own between repetitions — that is why benchmark-cache.sh spaces
# repetitions out with a cooldown.
set -eu

SERVER_PORT="${SERVER_PORT:-8080}"
MIN_BLOCKS="${MIN_BLOCKS:-7}"
READY_TIMEOUT="${READY_TIMEOUT:-300}"

if [ -z "${ETH_RPC_URL:-}" ]; then
  echo "error: ETH_RPC_URL must point at the light node" >&2
  exit 1
fi

SERVER_PID=""

cleanup() {
  [ -n "$SERVER_PID" ] && kill "$SERVER_PID" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

echo "==> waiting for light node RPC at $ETH_RPC_URL"
i=0
# The benchmark image is foundry-based and ships no curl; cast is used instead,
# matching run-cache-benchmark.sh.
until cast rpc --rpc-url "$ETH_RPC_URL" eth_blockNumber >/dev/null 2>&1; do
  i=$((i + 1))
  if [ "$i" -ge "$READY_TIMEOUT" ]; then
    echo "error: light node not answering after ${READY_TIMEOUT}s" >&2
    exit 1
  fi
  sleep 1
done
echo "==> light node ready"

echo "==> starting server"
LISTEN_ADDR=":$SERVER_PORT" botp &
SERVER_PID=$!

echo "==> running cache benchmark"
benchmark-cache \
  -url "http://127.0.0.1:$SERVER_PORT/cache" \
  -blocks-url "http://127.0.0.1:$SERVER_PORT/blocks" \
  -rpc-url "$ETH_RPC_URL" \
  -mine=false \
  -server-pid "$SERVER_PID" \
  -min-blocks "$MIN_BLOCKS" \
  -wait-timeout "${READY_TIMEOUT}s" \
  "$@"
