#!/usr/bin/env bash
# R14 — faults of the client's block source (ScienceDirect review, 4):
# unavailable, lagging, slow and inconsistent sources, and one switch to a
# healthy source afterwards. Anvil with 12-s blocks; the server is untouched.
# Extra args go to `wbotp-bench r14` (e.g. -trials 10).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R14
up_anvil
write_env "http://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" -set "c=3" \
  -set "L_max=120 s" -set "Skew maks=15 s" -set "Timeout generasi klien=15 s"
bench r14 -dir "$CDIR" -run-id "$RUN_ID" "$@"
summarize r14
