#!/usr/bin/env bash
# R10 — freshness when the chain view stops advancing but the node keeps
# answering (anvil stalled), and with a shifted server clock.
# Extra args go to `wbotp-bench r10` (e.g. -trials 1 -horizon 300s).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R10
up_anvil
write_env "http://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" -set "c=3" -set "L_max=120 s" -set "Skew maks=15 s"
bench r10 -dir "$CDIR" -run-id "$RUN_ID" "$@"
summarize r10
