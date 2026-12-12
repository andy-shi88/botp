#!/usr/bin/env bash
# R5 — availability with a dependency down (helios, exec, consensus, internet).
# Extra args go to `wbotp-bench r5` (e.g. -scenarios exec -outage 2m).
source "$(dirname -- "$0")/lib.sh"
restore() {
  # Never leave a dependency cut behind.
  docker start wbotp-helios >/dev/null 2>&1 || true
  for p in wbotp-exec-proxy wbotp-cons-proxy; do
    docker exec "$p" wget -qO- --post-data= http://127.0.0.1:8080/_proxy/unblock >/dev/null 2>&1 || true
  done
  down_all
}
trap restore EXIT
prepare_dir R5
limiter_on
up_light
write_env "http://wbotp-server-light:8080" "helios=http://wbotp-helios:8545" -set "c=3"
bench r5 -dir "$CDIR" -run-id "$RUN_ID" -chain "$CHAIN" "$@"
summarize r5
