#!/usr/bin/env bash
set -euo pipefail

IMAGE="${IMAGE:-botp-verify-benchmark:latest}"
OUT_DIR="${OUT_DIR:-$(pwd)/benchmark-out}"

ITERATIONS="${ITERATIONS:-110}"
WARMUP="${WARMUP:-10}"
REPETITIONS="${REPETITIONS:-10}"
SECRET="${SECRET:-supersecret}"
COOLDOWN="${COOLDOWN:-30}"

if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker not found in PATH" >&2
  exit 1
fi

mkdir -p "$OUT_DIR"

echo "==> building verify benchmark image ($IMAGE)"
docker build -f Dockerfile.verify -t "$IMAGE" .

args=(
  -iterations "$ITERATIONS"
  -warmup "$WARMUP"
  -repetitions "$REPETITIONS"
  -secret "$SECRET"
  -cooldown "${COOLDOWN}s"
  -out /out/verify_benchmark.csv
)

echo "==> running verify benchmark (1 CPU, 512MB memory, $ITERATIONS iters x $REPETITIONS reps)"
docker run --rm \
  --cpus=1 \
  --memory=512m \
  -v "$OUT_DIR:/out" \
  "$IMAGE" \
  "${args[@]}"

echo "==> done: results in $OUT_DIR/verify_benchmark.csv"
