#!/usr/bin/env bash
set -euo pipefail

IMAGE="${IMAGE:-botp-cache-benchmark:latest}"
LIGHT_IMAGE="${LIGHT_IMAGE:-botp-light-node:latest}"
OUT_DIR="${OUT_DIR:-$(pwd)/benchmark-out}"

# Dedicated docker network so the benchmark container can reach the light node
# by name without publishing any host ports.
DOCKER_NETWORK="${DOCKER_NETWORK:-botp-cache-bench}"
LIGHT_CONTAINER="${LIGHT_CONTAINER:-botp-cache-light-node}"
LIGHT_VOLUME="${LIGHT_VOLUME:-botp-cache-light-node-data}"

# Light node / testnet configuration (same knobs as scripts/run-light-node.sh).
NETWORK="${NETWORK:-sepolia}"
EXECUTION_RPC="${EXECUTION_RPC:-https://sepolia.gateway.tenderly.co}"
CONSENSUS_RPC="${CONSENSUS_RPC:-http://unstable.sepolia.beacon-api.nimbus.team}"
CHECKPOINT="${CHECKPOINT:-}"

# Per repetition: ITERATIONS refreshes are run, the leading WARMUP are discarded
# and the rest measured, then the script sleeps COOLDOWN between repetitions (the
# light node cannot be mined, so the chain advances on its own in that window).
REPETITIONS="${REPETITIONS:-10}"
ITERATIONS="${ITERATIONS:-110}"
WARMUP="${WARMUP:-10}"
MIN_BLOCKS="${MIN_BLOCKS:-7}"
COOLDOWN="${COOLDOWN:-30}"

if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker not found in PATH" >&2
  exit 1
fi

mkdir -p "$OUT_DIR"

cleanup() {
  status=$?
  if [ "$status" -ne 0 ] && docker container inspect "$LIGHT_CONTAINER" >/dev/null 2>&1; then
    docker logs "$LIGHT_CONTAINER" >"$OUT_DIR/cache_benchmark_light_node.log" 2>&1 || true
    echo "==> light node logs written to $OUT_DIR/cache_benchmark_light_node.log" >&2
  fi
  docker rm -f "$LIGHT_CONTAINER" >/dev/null 2>&1 || true
  docker network rm "$DOCKER_NETWORK" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

echo "==> building cache benchmark image ($IMAGE)"
docker build -f Dockerfile.cache -t "$IMAGE" .

echo "==> building light node image ($LIGHT_IMAGE)"
docker build -f Dockerfile.light-node -t "$LIGHT_IMAGE" .

echo "==> starting light node ($NETWORK)"
docker network create "$DOCKER_NETWORK" >/dev/null 2>&1 || true
docker rm -f "$LIGHT_CONTAINER" >/dev/null 2>&1 || true
docker run -d --name "$LIGHT_CONTAINER" \
  --network "$DOCKER_NETWORK" \
  --restart unless-stopped \
  -v "$LIGHT_VOLUME:/data" \
  -e "NETWORK=$NETWORK" \
  -e "EXECUTION_RPC=$EXECUTION_RPC" \
  -e "CONSENSUS_RPC=$CONSENSUS_RPC" \
  -e "CHECKPOINT=$CHECKPOINT" \
  -e "RPC_BIND=0.0.0.0" \
  "$LIGHT_IMAGE" >/dev/null

args=(
  -repetitions "$REPETITIONS"
  -iterations "$ITERATIONS"
  -warmup "$WARMUP"
  -min-blocks "$MIN_BLOCKS"
  -cooldown "${COOLDOWN}s"
  -out /out/cache_benchmark.csv
)

echo "==> running cache benchmark (1 CPU, 512MB memory, $REPETITIONS reps x $ITERATIONS iterations)"
docker run --rm \
  --cpus=1 \
  --memory=512m \
  --network "$DOCKER_NETWORK" \
  -e "ETH_RPC_URL=http://$LIGHT_CONTAINER:8545" \
  -v "$OUT_DIR:/out" \
  --entrypoint /usr/local/bin/run-cache-benchmark-light.sh \
  "$IMAGE" \
  "${args[@]}"

echo "==> done: results in $OUT_DIR/cache_benchmark.csv (+ _summary.csv)"
echo "    note: 'time taken' includes the light node's block verification, while"
echo "          'cpu usage'/'memory usage' are the auth server's own."
