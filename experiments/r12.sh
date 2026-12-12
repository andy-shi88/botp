#!/usr/bin/env bash
# R12 — online guessing and the attempt limit (review 7, M1), against anvil:
# brute force without a limit, with the account limit, and the lockout
# denial of service against a legitimate user.
# Extra args go to `wbotp-bench r12` (e.g. -parts limit -periods 3 -period 30s).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R12
export TRUST_CLIENT_HEADER=1
up_anvil
write_env "http://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" -set "c=3" \
  -set "Batas percobaan uji=diatur lewat admin API per bagian (lihat summary.md)"
bench r12 -dir "$CDIR" -run-id "$RUN_ID" "$@"
summarize r12
