#!/usr/bin/env bash
# R13 — testbed baseline (review 7, M3): TOTP (+-1 step) and HOTP (look-ahead
# 10) on the same server as WB-OTP, under client and server clock skew, HOTP
# counter desync, and the lifetime of a captured unused code. Anvil.
# Extra args go to `wbotp-bench r13` (e.g. -parts client_skew -trials 20).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R13
up_anvil
write_env "http://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" -set "c=3" \
  -set "TOTP=langkah 30 s, +-1 langkah, HMAC-SHA-512" -set "HOTP=look-ahead 10, HMAC-SHA-512" \
  -set "L_max=120 s" -set "Skew maks=15 s"
bench r13 -dir "$CDIR" -run-id "$RUN_ID" "$@"
summarize r13
