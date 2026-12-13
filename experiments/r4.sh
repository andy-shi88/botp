#!/usr/bin/env bash
# R4 — end-to-end WB-OTP (w=7, c=3) vs bOTP (w=1, c=0) on $CHAIN.
# Extra args go to `wbotp-bench r4` (e.g. -trials 10 -delays 0,10 -parallel 4).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R4
limiter_on
up_light
write_env "http://wbotp-server-light:8080,http://wbotp-server-botp:8080" "helios=http://wbotp-helios:8545" \
  -set "c=3 (WB-OTP), 0 (bOTP)"
bench r4 -dir "$CDIR" -run-id "$RUN_ID" -chain "$CHAIN" "$@"
summarize r4
