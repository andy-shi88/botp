#!/usr/bin/env bash
set -euo pipefail

IMAGE="${IMAGE:-botp-benchmark:latest}"
OUT_DIR="${OUT_DIR:-$(pwd)/benchmark-out}"

NODES="${NODES:-}"
ITERATIONS="${ITERATIONS:-110}"
WARMUP="${WARMUP:-10}"
REPETITIONS="${REPETITIONS:-10}"
OFFSET="${OFFSET:-3}"
COOLDOWN="${COOLDOWN:-30}"

if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker not found in PATH" >&2
  exit 1
fi

mkdir -p "$OUT_DIR"

echo "==> building benchmark image ($IMAGE)"
docker build -f Dockerfile.benchmark -t "$IMAGE" .

args=(
  -iterations "$ITERATIONS"
  -warmup "$WARMUP"
  -repetitions "$REPETITIONS"
  -offset "$OFFSET"
  -cooldown "${COOLDOWN}s"
  -out /out/otp_benchmark.csv
)
if [[ -n "$NODES" ]]; then
  args+=( -nodes "$NODES" )
fi

echo "==> running benchmark (1 CPU, 512MB memory, $ITERATIONS iters x $REPETITIONS reps)"
docker run --rm \
  --cpus=1 \
  --memory=512m \
  -v "$OUT_DIR:/out" \
  "$IMAGE" \
  "${args[@]}"

echo "==> done: results in $OUT_DIR/otp_benchmark.csv"
