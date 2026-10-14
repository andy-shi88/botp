#!/usr/bin/env bash
set -euo pipefail

IMAGE="${IMAGE:-botp-cache-benchmark:latest}"
OUT_DIR="${OUT_DIR:-$(pwd)/benchmark-out}"

REPETITIONS="${REPETITIONS:-10}"
WARMUP="${WARMUP:-3}"
MIN_BLOCKS="${MIN_BLOCKS:-7}"
COOLDOWN="${COOLDOWN:-5}"

if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker not found in PATH" >&2
  exit 1
fi

mkdir -p "$OUT_DIR"

echo "==> building cache benchmark image ($IMAGE)"
docker build -f Dockerfile.cache -t "$IMAGE" .

args=(
  -repetitions "$REPETITIONS"
  -warmup "$WARMUP"
  -min-blocks "$MIN_BLOCKS"
  -cooldown "${COOLDOWN}s"
  -out /out/cache_benchmark.csv
)

echo "==> running cache benchmark (1 CPU, 512MB memory, $REPETITIONS reps)"
docker run --rm \
  --cpus=1 \
  --memory=512m \
  -v "$OUT_DIR:/out" \
  "$IMAGE" \
  "${args[@]}"

echo "==> done: results in $OUT_DIR/cache_benchmark.csv"
