#!/usr/bin/env bash
# R1 — replay and atomicity (anvil). Extra args go to `wbotp-bench r1`
# (e.g. -trials 20 -consecutive-trials 5 for a smoke run).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R1
up_anvil
write_env "http://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" -set "c=3"
bench r1 -dir "$CDIR" -run-id "$RUN_ID" "$@"
summarize r1
