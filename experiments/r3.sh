#!/usr/bin/env bash
# R3 — block-offset tolerance sweep (anvil). Extra args go to `wbotp-bench r3`
# (e.g. -windows 7 -trials 10; -c-mode ceil to use c=⌈(w−1)/2⌉).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R3
up_anvil
write_env "http://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" \
  -set "c=⌊(w−1)/2⌋ per w kecuali -c-mode diubah"
bench r3 -dir "$CDIR" -run-id "$RUN_ID" "$@"
summarize r3
