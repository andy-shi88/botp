#!/bin/sh
# Run a local Ethereum light node (Helios) in Docker and point the auth server
# at it, so block hashes are cached from a locally verified node instead of a
# public RPC.
#
# Usage:
#   scripts/run-light-node.sh [up|down|logs|status|build|stack|stack-down]
#
# Commands:
#   up          (default) start the light node on RPC_PORT, wait until ready
#   down        stop and remove the light node container
#   logs        follow the light node logs
#   status      show container state + the latest block hashes it serves
#   build       (re)build the light node image
#   stack       run light node + auth server together (docker compose)
#   stack-down  stop the compose stack
#
# Common overrides (env vars):
#   NETWORK=sepolia
#   EXECUTION_RPC=https://sepolia.gateway.tenderly.co
#   CONSENSUS_RPC=http://unstable.sepolia.beacon-api.nimbus.team
#   RPC_PORT=8545            SERVER_PORT=8080
#   CHECKPOINT=0x...         LOAD_EXTERNAL_FALLBACK=1
#   IMAGE=botp-light-node:latest   CONTAINER=botp-light-node
#   BUILD=auto|always|never        WAIT_SECONDS=120
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
COMPOSE_FILE="${COMPOSE_FILE:-$ROOT_DIR/docker-compose.light-node.yml}"

IMAGE="${IMAGE:-botp-light-node:latest}"
CONTAINER="${CONTAINER:-botp-light-node}"
VOLUME="${VOLUME:-botp-light-node-data}"
DOCKERFILE="${DOCKERFILE:-$ROOT_DIR/Dockerfile.light-node}"

NETWORK="${NETWORK:-sepolia}"
EXECUTION_RPC="${EXECUTION_RPC:-https://sepolia.gateway.tenderly.co}"
CONSENSUS_RPC="${CONSENSUS_RPC:-http://unstable.sepolia.beacon-api.nimbus.team}"
RPC_PORT="${RPC_PORT:-8545}"
RPC_BIND="${RPC_BIND:-0.0.0.0}"
CHECKPOINT="${CHECKPOINT:-}"
LOAD_EXTERNAL_FALLBACK="${LOAD_EXTERNAL_FALLBACK:-0}"
SERVER_PORT="${SERVER_PORT:-8080}"
BUILD="${BUILD:-auto}"
WAIT_SECONDS="${WAIT_SECONDS:-120}"

RPC_URL="http://127.0.0.1:$RPC_PORT"

usage() {
  sed -n '2,25p' "$0" | sed 's/^# \{0,1\}//'
}

log() { echo "==> $*"; }

# rpc <method> <params-json>
rpc() {
  curl -sf -m 5 -X POST -H 'content-type: application/json' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$1\",\"params\":$2}" \
    "$RPC_URL" 2>/dev/null
}

build_image() {
  case "$BUILD" in
    never) return 0 ;;
    always) log "building $IMAGE"; docker build -q -f "$DOCKERFILE" -t "$IMAGE" "$ROOT_DIR" >/dev/null ;;
    *)
      if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
        log "building $IMAGE (first run)"
        docker build -q -f "$DOCKERFILE" -t "$IMAGE" "$ROOT_DIR" >/dev/null
      fi
      ;;
  esac
}

wait_for_rpc() {
  log "waiting for the light node to sync (up to ${WAIT_SECONDS}s)"
  i=0
  while [ "$i" -lt "$WAIT_SECONDS" ]; do
    if rpc eth_blockNumber '[]' | grep -q '"result"'; then
      log "light node ready after ${i}s"
      return 0
    fi
    i=$((i + 1))
    sleep 1
  done
  echo "!! light node did not become ready in ${WAIT_SECONDS}s; see: $0 logs" >&2
  return 1
}

print_handoff() {
  latest_hex=$(rpc eth_blockNumber '[]' | grep -o '"result":"0x[0-9a-f]*"' | grep -o '0x[0-9a-f]*' || true)
  latest=$((latest_hex))
  cat <<EOF

Light node is serving verified JSON-RPC at:
  $RPC_URL            (network: $NETWORK, latest block: $latest)

Point the auth server at it:
  ETH_RPC_URL=$RPC_URL go run .      # or: ETH_RPC_URL=$RPC_URL ./botp

Then check the block-hash cache it fills from the light node:
  curl -s localhost:${SERVER_PORT}/blocks | jq
  curl -s -X POST localhost:${SERVER_PORT}/cache | jq

Prefer running both in Docker?  $0 stack
EOF
}

show_status() {
  if ! docker container inspect "$CONTAINER" >/dev/null 2>&1; then
    log "container '$CONTAINER' is not running; start it with: $0 up"
    return 0
  fi
  docker ps --filter "name=^${CONTAINER}$" \
    --format 'container: {{.Names}}  status: {{.Status}}  ports: {{.Ports}}'
  if ! rpc eth_blockNumber '[]' | grep -q '"result"'; then
    log "light node RPC not answering yet at $RPC_URL"
    return 0
  fi
  latest_hex=$(rpc eth_blockNumber '[]' | grep -o '"result":"0x[0-9a-f]*"' | grep -o '0x[0-9a-f]*')
  latest=$((latest_hex))
  echo "latest block: $latest  ($RPC_URL)"
  echo "latest block hashes served by the light node:"
  off=0
  while [ "$off" -lt 7 ]; do
    hex=$(printf '0x%x' $((latest - off)))
    hash=$(rpc eth_getBlockByNumber "[\"$hex\",false]" \
      | grep -o '"hash":"0x[0-9a-f]*"' | head -1 | grep -o '0x[0-9a-f]*' || true)
    if [ -n "$hash" ]; then
      echo "  $hex  $hash"
    else
      echo "  $hex  <unavailable>"
    fi
    off=$((off + 1))
  done
}

cmd_up() {
  build_image
  if docker container inspect "$CONTAINER" >/dev/null 2>&1; then
    log "recreating container '$CONTAINER'"
    docker rm -f "$CONTAINER" >/dev/null
  fi
  log "starting light node ($NETWORK)"
  docker run -d --name "$CONTAINER" \
    --restart unless-stopped \
    -p "${RPC_PORT}:8545" \
    -v "${VOLUME}:/data" \
    -e "NETWORK=$NETWORK" \
    -e "EXECUTION_RPC=$EXECUTION_RPC" \
    -e "CONSENSUS_RPC=$CONSENSUS_RPC" \
    -e "RPC_BIND=$RPC_BIND" \
    -e "RPC_PORT=8545" \
    -e "CHECKPOINT=$CHECKPOINT" \
    -e "LOAD_EXTERNAL_FALLBACK=$LOAD_EXTERNAL_FALLBACK" \
    "$IMAGE" >/dev/null
  wait_for_rpc
  print_handoff
}

cmd_down() {
  if docker container inspect "$CONTAINER" >/dev/null 2>&1; then
    log "stopping '$CONTAINER'"
    docker rm -f "$CONTAINER" >/dev/null
  else
    log "container '$CONTAINER' is not running"
  fi
  log "data volume '$VOLUME' kept (delete with: docker volume rm $VOLUME)"
}

cmd_stack() {
  log "starting light node + auth server (docker compose)"
  ( cd "$ROOT_DIR" && NETWORK="$NETWORK" EXECUTION_RPC="$EXECUTION_RPC" \
      CONSENSUS_RPC="$CONSENSUS_RPC" RPC_PORT="$RPC_PORT" SERVER_PORT="$SERVER_PORT" \
      CHECKPOINT="$CHECKPOINT" LOAD_EXTERNAL_FALLBACK="$LOAD_EXTERNAL_FALLBACK" \
      docker compose -f "$COMPOSE_FILE" up -d --build )
  log "auth server:  curl -s localhost:${SERVER_PORT}/blocks | jq"
  log "force cache refresh: curl -s -X POST localhost:${SERVER_PORT}/cache | jq"
}

cmd="${1:-up}"
if [ "$#" -gt 0 ]; then shift; fi

case "$cmd" in
  up)         cmd_up ;;
  down)       cmd_down ;;
  logs)       docker logs -f "$CONTAINER" ;;
  status)     show_status ;;
  build)      BUILD=always build_image ;;
  stack)      cmd_stack ;;
  stack-down) ( cd "$ROOT_DIR" && docker compose -f "$COMPOSE_FILE" down ) ;;
  -h|--help|help) usage ;;
  *) usage; exit 1 ;;
esac
