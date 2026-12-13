#!/usr/bin/env bash
# R2 — verify paths (anvil), cache refresh on Helios, CPU per container,
# Helios outbound traffic. Extra args go to `wbotp-bench r2`
# (e.g. -repetitions 2 -gap-repetitions 1).
#   R2_ONLY=verify   skip the Helios part (no light node is started)
source "$(dirname -- "$0")/lib.sh"
trap 'stop_sampler; down_all' EXIT
#   TLS=1            serve the anvil server over HTTPS (self-signed cert)
prepare_dir R2
R2_ONLY="${R2_ONLY:-verify,refresh}"
scheme=http
if [ "${TLS:-0}" = "1" ]; then
  BENCH_NAME=wbotp-bench-cert bench gencert -dir /results/_tls -hosts "localhost,wbotp-server,127.0.0.1"
  export TLS_CERT=/tls/cert.pem TLS_KEY=/tls/key.pem
  scheme=https
fi
up_anvil
servers="$scheme://wbotp-server:8080" rpcs="anvil=http://wbotp-anvil:8545"
containers="wbotp-server,wbotp-bench"
case ",$R2_ONLY," in *,refresh,*)
  up_light
  servers="$servers,http://wbotp-server-light:8080" rpcs="$rpcs,helios=http://wbotp-helios:8545"
  containers="$containers,wbotp-helios,wbotp-server-light,wbotp-exec-proxy,wbotp-cons-proxy"
esac
write_env "$servers" "$rpcs" -set "c=3" -set "TLS=$([ "$scheme" = https ] && echo aktif || echo nonaktif)"
start_sampler "$containers"
bench r2 -dir "$CDIR" -run-id "$RUN_ID" -light-chain "$CHAIN" -only "$R2_ONLY" -server "$scheme://wbotp-server:8080" "$@"
stop_sampler
summarize r2
