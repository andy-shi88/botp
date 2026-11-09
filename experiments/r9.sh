#!/usr/bin/env bash
# R9 — OTP generation per client node ($CHAIN). No servers needed.
# Extra args go to `wbotp-bench r9` (e.g. -repetitions 1 -cooldown 0s).
source "$(dirname -- "$0")/lib.sh"
prepare_dir R9
write_env "" "" -set "c=3"
bench r9 -dir "$CDIR" -run-id "$RUN_ID" -chain "$CHAIN" "$@"
summarize r9
