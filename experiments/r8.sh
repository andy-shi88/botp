#!/usr/bin/env bash
# R8 — open-loop load test against the anvil server (cache frozen).
#
#   P95_LIMIT_MS=50   p95 limit, fixed BEFORE the test
#   TLS=1             serve HTTPS with a self-signed cert
#   BENCH_CPUS=2      CPUs for the generator container
#   R8_RATES=...      comma-separated stage rates (req/s)
#
# Generator on another host (recommended): start the stack here with
# KEEP_UP=1 ONLY_STACK=1 ./experiments/r8.sh, then on the other host run
#   wbotp-bench r8 -url http://<this-host>:8080 -dir results/R8 -p95-limit-ms 50
# copy raw.csv/stages.csv back into results/R8 and run the summarize step.
source "$(dirname -- "$0")/lib.sh"
trap 'stop_sampler; down_all' EXIT
P95_LIMIT_MS="${P95_LIMIT_MS:-50}"
prepare_dir R8
scheme=http
if [ "${TLS:-0}" = "1" ]; then
  BENCH_NAME=wbotp-bench-cert bench gencert -dir /results/_tls -hosts "localhost,wbotp-server,127.0.0.1,$(hostname)"
  export TLS_CERT=/tls/cert.pem TLS_KEY=/tls/key.pem
  scheme=https
fi
up_anvil
if [ "${ONLY_STACK:-0}" = "1" ]; then
  KEEP_UP=1
  log "stack is up on port ${SERVER_PORT:-8080}; run the generator elsewhere"
  exit 0
fi
write_env "$scheme://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" -set "c=3" \
  -set "Batas p95 (ms)=$P95_LIMIT_MS" -set "TLS=$([ "$scheme" = https ] && echo aktif || echo nonaktif)" \
  -set "Host generator=container wbotp-bench di host yang sama ($BENCH_CPUS CPU)"
start_sampler "wbotp-server,wbotp-bench"
args=(-dir "$CDIR" -run-id "$RUN_ID" -url "$scheme://wbotp-server:8080" -p95-limit-ms "$P95_LIMIT_MS")
[ -n "${R8_RATES:-}" ] && args+=(-rates "$R8_RATES")
bench r8 "${args[@]}" "$@"
stop_sampler
summarize r8
