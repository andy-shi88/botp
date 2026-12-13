#!/usr/bin/env bash
# R6 — code lifetime on $CHAIN (replay check off for this run only).
# Extra args go to `wbotp-bench r6` (e.g. -codes 10).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R6
limiter_on
up_light
write_env "http://wbotp-server-light:8080" "helios=http://wbotp-helios:8545" -set "c=3"
bench r6 -dir "$CDIR" -run-id "$RUN_ID" -chain "$CHAIN" "$@"
summarize r6
