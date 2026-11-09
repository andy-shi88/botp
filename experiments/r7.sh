#!/usr/bin/env bash
# R7 — reorg handling (anvil). Extra args go to `wbotp-bench r7`
# (e.g. -depths 2 -trials 3).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R7
up_anvil
write_env "http://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" -set "c=3"
bench r7 -dir "$CDIR" -run-id "$RUN_ID" "$@"
summarize r7
