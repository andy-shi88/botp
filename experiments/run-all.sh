#!/usr/bin/env bash
# Runs the experiments in to-run.md order. A failing experiment does not stop
# the others; the script exits non-zero if any failed.
#
#   ./experiments/run-all.sh                 # r1 … r9
#   ONLY=r1,r3,r7 ./experiments/run-all.sh   # anvil-only subset
set -uo pipefail
DIR=$(cd -- "$(dirname -- "$0")" && pwd)
ONLY="${ONLY:-r1,r2,r3,r4,r5,r6,r7,r8,r9}"
# shellcheck source=lib.sh
source "$DIR/lib.sh"
set +e
build_images || exit 1
mkdir -p "$RESULTS_DIR/_logs"
failed=()
for r in ${ONLY//,/ }; do
  log "$r — $(date '+%Y-%m-%d %H:%M:%S')"
  if "$DIR/$r.sh" 2>&1 | tee "$RESULTS_DIR/_logs/$r.log"; then
    echo "==> $r ok"
  else
    echo "==> $r FAILED (log: $RESULTS_DIR/_logs/$r.log)"
    failed+=("$r")
  fi
done
[ ${#failed[@]} -eq 0 ] || { echo "failed: ${failed[*]}" >&2; exit 1; }
