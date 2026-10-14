#!/usr/bin/env bash
# Run all three benchmarks back to back with a single command.
#
#   ./benchmark-all.sh                        # otp, then verify, then cache
#   ONLY=cache ./benchmark-all.sh             # just one (comma-separated list)
#   CACHE_REPETITIONS=3 VERIFY_COOLDOWN=5 ./benchmark-all.sh
#
# Each benchmark delegates to its own script (benchmark-otp.sh,
# benchmark-verify.sh, benchmark-cache.sh) with a shared OUT_DIR. Console output
# is also saved to OUT_DIR/logs/<name>.log, and a failing benchmark does not stop
# the others — the wrapper reports at the end and exits non-zero if any failed.
# A machine-readable summary is written to OUT_DIR/benchmark_all_summary.csv.
#
# Env vars pass straight through to the individual scripts (REPETITIONS,
# ITERATIONS, WARMUP, COOLDOWN, MIN_BLOCKS, NODES, OFFSET, SECRET, NETWORK,
# EXECUTION_RPC, CONSENSUS_RPC, ...). To override one for a single benchmark,
# prefix it with that benchmark's name: OTP_*, VERIFY_*, CACHE_*
# (e.g. CACHE_ITERATIONS=200 only affects the cache benchmark).
#
# Requirements: docker, and outbound network access (the OTP benchmark talks to
# public Ethereum RPC nodes; the cache benchmark runs a light node against a
# testnet execution + consensus endpoint).
set -euo pipefail

ROOT_DIR=$(cd -- "$(dirname -- "$0")" && pwd)
OUT_DIR="${OUT_DIR:-$ROOT_DIR/benchmark-out}"
LOG_DIR="${LOG_DIR:-$OUT_DIR/logs}"
ONLY="${ONLY:-otp,verify,cache}"

# Variables the individual scripts read, which can also be overridden per
# benchmark via a PREFIX_ name.
OVERRIDABLE="OUT_DIR REPETITIONS ITERATIONS WARMUP COOLDOWN MIN_BLOCKS OFFSET
NODES SECRET IMAGE NETWORK EXECUTION_RPC CONSENSUS_RPC CHECKPOINT"

if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker not found in PATH" >&2
  exit 1
fi

mkdir -p "$OUT_DIR" "$LOG_DIR"

names=()
statuses=()
durations=()
failures=0

selected() {
  case ",$ONLY," in
    *",$1,"*) return 0 ;;
    *) return 1 ;;
  esac
}

# indirect_get NAME — print the value of the variable named by $1 (bash 3.2 safe).
indirect_get() {
  eval "printf '%s' \"\${$1:-}\""
}

run_benchmark() {
  name="$1"
  prefix="$2"
  script="$3"

  if ! selected "$name"; then
    echo "==> skipping $name (ONLY=$ONLY)"
    return 0
  fi

  log="$LOG_DIR/$name.log"
  echo
  echo "=================================================================="
  echo "==> $name benchmark — $(date '+%Y-%m-%d %H:%M:%S')"
  echo "=================================================================="

  start=$(date +%s)
  status=ok
  if (
      # Per-benchmark overrides (e.g. CACHE_REPETITIONS) win over shared values.
      for var in $OVERRIDABLE; do
        val=$(indirect_get "${prefix}_${var}")
        [ -n "$val" ] && export "$var=$val"
      done
      exec "$script"
    ) 2>&1 | tee "$log"
  then
    :
  else
    status=failed
    failures=$((failures + 1))
  fi
  end=$(date +%s)
  dur=$((end - start))

  names+=("$name")
  statuses+=("$status")
  durations+=("$dur")

  echo "==> $name: $status in ${dur}s (log: $log)"
}

cd "$ROOT_DIR"

run_benchmark otp OTP ./benchmark-otp.sh
run_benchmark verify VERIFY ./benchmark-verify.sh
run_benchmark cache CACHE ./benchmark-cache.sh

{ echo "benchmark,status,duration (s)"
  i=0
  while [ "$i" -lt "${#names[@]}" ]; do
    echo "${names[$i]},${statuses[$i]},${durations[$i]}"
    i=$((i + 1))
  done
} >"$OUT_DIR/benchmark_all_summary.csv"

echo
echo "=================================================================="
echo "==> summary"
echo "=================================================================="
i=0
total=0
while [ "$i" -lt "${#names[@]}" ]; do
  printf '  %-7s %-7s %5ss\n' "${names[$i]}" "${statuses[$i]}" "${durations[$i]}"
  total=$((total + ${durations[$i]}))
  i=$((i + 1))
done
echo "  total   ${total}s"
echo "  results in $OUT_DIR (logs in $LOG_DIR)"

if [ "$failures" -ne 0 ]; then
  echo "==> $failures benchmark(s) failed" >&2
  exit 1
fi
