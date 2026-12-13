#!/usr/bin/env bash
# Shared helpers for experiments/r*.sh. Source it; do not run it.
#
# Common env vars:
#   CHAIN=mainnet|sepolia     chain for Helios and the client nodes (R2 refresh, R4–R6, R9)
#   STATE_BACKEND=memory|redis  consumed-state backend of the servers
#   CACHE_MAX_AGE=36s         server cache age limit
#   CACHE_POLL_INTERVAL=10s   server poll interval
#   RESULTS_DIR=./results     output root (results/R{n})
#   FRESH=1                   archive an existing results/R{n} before running (0 = append)
#   KEEP_UP=1                 leave the containers running afterwards
#   CHECKPOINT=0x...          Helios weak-subjectivity checkpoint (auto-resolved if empty)
#   CHECKPOINT_CROSSCHECK=1   require every other source to report the resolved
#                             checkpoint root as a canonical block (default 1)
#   EXEC_UPSTREAM / CONS_UPSTREAM   override the Helios upstream RPCs; a
#                             comma-separated list gives the rpcproxy several
#                             providers to fail over between (redundant runs)
#   FOUNDRY_IMAGE             anvil image (default ghcr.io/foundry-rs/foundry:latest)
set -euo pipefail

EXP_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
ROOT_DIR=$(cd -- "$EXP_DIR/.." && pwd)

export RESULTS_DIR="${RESULTS_DIR:-$ROOT_DIR/results}"
export PROXY_LOG_DIR="${PROXY_LOG_DIR:-$RESULTS_DIR/_proxylogs}"
export CHAIN="${CHAIN:-mainnet}"
export STATE_BACKEND="${STATE_BACKEND:-memory}"
export CACHE_MAX_AGE="${CACHE_MAX_AGE:-36s}"
export CACHE_POLL_INTERVAL="${CACHE_POLL_INTERVAL:-10s}"
export FOUNDRY_IMAGE="${FOUNDRY_IMAGE:-ghcr.io/foundry-rs/foundry:latest}"
export BENCH_CPUS="${BENCH_CPUS:-1.0}"

case "$CHAIN" in
  mainnet)
    export EXEC_UPSTREAM="${EXEC_UPSTREAM:-https://mainnet.gateway.tenderly.co}"
    # www.lightclientdata.org (Helios' own default) answered 503 in Nov 2026.
    export CONS_UPSTREAM="${CONS_UPSTREAM:-http://unstable.mainnet.beacon-api.nimbus.team}"
    ;;
  sepolia)
    export EXEC_UPSTREAM="${EXEC_UPSTREAM:-https://sepolia.gateway.tenderly.co}"
    export CONS_UPSTREAM="${CONS_UPSTREAM:-http://unstable.sepolia.beacon-api.nimbus.team}"
    ;;
  *) echo "error: CHAIN must be mainnet or sepolia" >&2; exit 1 ;;
esac

COMMIT=$(git -C "$ROOT_DIR" rev-parse --short HEAD 2>/dev/null || echo unknown)
if [ -n "$(git -C "$ROOT_DIR" status --porcelain 2>/dev/null)" ]; then
  COMMIT="$COMMIT-dirty"
fi
export COMMIT

mkdir -p "$RESULTS_DIR" "$PROXY_LOG_DIR" "$RESULTS_DIR/_tls"

compose() { docker compose -f "$EXP_DIR/compose.yml" "$@"; }

profiles_anvil() {
  local p="--profile anvil"
  [ "$STATE_BACKEND" = "redis" ] && p="$p --profile redis"
  echo "$p"
}

log() { printf '\n==> %s\n' "$*"; }

build_images() {
  log "building images (commit $COMMIT)"
  compose --profile anvil --profile light --profile tools build
}

up_anvil() {
  log "starting anvil + server (backend=$STATE_BACKEND)"
  # shellcheck disable=SC2046
  compose $(profiles_anvil) up -d --force-recreate --wait --wait-timeout 300
}

# Helios needs a recent finalized checkpoint. The entrypoint asks the consensus
# upstream (through the proxy); if that fails it falls back to a built-in one
# that is usually stale. So resolve it here first, from the first consensus
# upstream or a checkpoint-sync provider, and (CHECKPOINT_CROSSCHECK=1)
# require every other source to know the root as a canonical block, so a
# single provider cannot place Helios on a chain of its choice.
checkpoint_sources() {
  local s
  for s in ${CONS_UPSTREAM//,/ }; do echo "$s"; done
  if [ "$CHAIN" = "mainnet" ]; then
    for s in ${CHECKPOINT_SOURCES:-https://sync-mainnet.beaconcha.in https://mainnet-checkpoint-sync.attestant.io}; do echo "$s"; done
  fi
}

# crosscheck_checkpoint <root> <epoch> <source it came from>: asks every other
# source whether it knows <root> as a canonical block (/eth/v1/beacon/headers);
# a source without that endpoint is compared on its finalized checkpoint
# (same epoch must give the same root). Fails only on a disagreement; sets
# CHECKPOINT_CHECK for env.md.
crosscheck_checkpoint() {
  local root="$1" epoch="$2" from="$3" src agree=0 disagree=0 unknown=0 out fc fe fr
  for src in $(checkpoint_sources); do
    [ "$src" = "$from" ] && continue
    out=$(curl -fsS -m 20 "$src/eth/v1/beacon/headers/$root" 2>/dev/null | tr -d ' \n' || true)
    if echo "$out" | grep -q '"canonical":true'; then
      agree=$((agree + 1)); continue
    fi
    if echo "$out" | grep -q '"canonical":false'; then
      disagree=$((disagree + 1))
      echo "warning: $src reports checkpoint $root as NOT canonical" >&2
      continue
    fi
    fc=$(curl -fsS -m 20 "$src/eth/v1/beacon/states/finalized/finality_checkpoints" 2>/dev/null \
      | tr -d ' \n' | grep -o '"finalized":{[^}]*}' || true)
    fe=$(echo "$fc" | grep -o '"epoch":"[0-9]*"' | grep -o '[0-9][0-9]*' || true)
    fr=$(echo "$fc" | grep -o '0x[0-9a-fA-F]\{64\}' | head -1 || true)
    if [ -n "$fe" ] && [ "$fe" = "$epoch" ]; then
      if [ "$fr" = "$root" ]; then
        agree=$((agree + 1))
      else
        disagree=$((disagree + 1))
        echo "warning: $src has finalized root $fr at epoch $epoch, not $root" >&2
      fi
    else
      unknown=$((unknown + 1)) # unreachable, or finalized a different epoch just now
    fi
  done
  export CHECKPOINT_CHECK="from $from (epoch $epoch); confirmed by $agree other source(s), contradicted by $disagree, unconfirmed $unknown"
  log "checkpoint cross-check: $CHECKPOINT_CHECK"
  if [ "$disagree" -gt 0 ]; then
    echo "error: checkpoint $root contradicted by another source; refusing to start Helios (CHECKPOINT_CROSSCHECK=0 skips the check)" >&2
    return 1
  fi
  if [ "$agree" -lt 1 ]; then
    echo "warning: checkpoint $root not confirmed by any independent source (recorded in env.md)" >&2
  fi
}

resolve_checkpoint() {
  if [ -n "${CHECKPOINT:-}" ]; then
    export CHECKPOINT_CHECK="${CHECKPOINT_CHECK:-pinned by the operator (CHECKPOINT)}"
    return 0
  fi
  local src root
  for src in $(checkpoint_sources); do
    local fin epoch
    fin=$(curl -fsS -m 20 "$src/eth/v1/beacon/states/finalized/finality_checkpoints" 2>/dev/null \
      | tr -d ' \n' | grep -o '"finalized":{[^}]*}' || true)
    root=$(echo "$fin" | grep -o '0x[0-9a-fA-F]\{64\}' | head -1 || true)
    epoch=$(echo "$fin" | grep -o '"epoch":"[0-9]*"' | grep -o '[0-9][0-9]*' || true)
    if [ -n "$root" ]; then
      export CHECKPOINT="$root"
      log "$CHAIN checkpoint $root epoch ${epoch:-?} (from $src)"
      if [ "${CHECKPOINT_CROSSCHECK:-1}" = "1" ]; then
        crosscheck_checkpoint "$root" "${epoch:-?}" "$src" || return 1
      else
        export CHECKPOINT_CHECK="from $src; not cross-checked (CHECKPOINT_CROSSCHECK=0)"
      fi
      return 0
    fi
  done
  echo "warning: could not resolve a $CHAIN checkpoint; Helios falls back to its built-in one (set CHECKPOINT=0x...)" >&2
  export CHECKPOINT_CHECK="unresolved; Helios built-in checkpoint"
}

# limiter_on — the production attempt limit for runs that measure the final
# design end to end (r4, r5, r6); fresh accounts, so it does not change their
# outcomes. Override with ATTEMPT_LIMIT_ACCOUNT=0 etc.
limiter_on() {
  export ATTEMPT_LIMIT_ACCOUNT="${ATTEMPT_LIMIT_ACCOUNT:-10}"
  export ATTEMPT_LIMIT_CLIENT="${ATTEMPT_LIMIT_CLIENT:-5}"
  export ATTEMPT_PERIOD="${ATTEMPT_PERIOD:-15m}"
}

up_light() {
  resolve_checkpoint || exit 1
  log "starting Helios ($CHAIN) behind rpcproxy + light servers (this can take a few minutes)"
  compose --profile light up -d --wait --wait-timeout 1200
}

down_all() {
  [ "${KEEP_UP:-0}" = "1" ] && return 0
  log "stopping containers"
  compose --profile anvil --profile redis --profile replica --profile light --profile tools down --remove-orphans >/dev/null 2>&1 || true
}

# prepare_dir R1 — creates results/R1 (archiving an older run unless FRESH=0)
# and sets RUN_ID / OUT (host path) / CDIR (container path).
prepare_dir() {
  local id="$1"
  OUT="$RESULTS_DIR/$id"
  CDIR="/results/$id"
  RUN_ID="$id-$(date -u +%Y%m%dT%H%M%SZ)"
  if [ -d "$OUT" ] && [ -n "$(ls -A "$OUT" 2>/dev/null)" ] && [ "${FRESH:-1}" = "1" ]; then
    mkdir -p "$RESULTS_DIR/archive"
    mv "$OUT" "$RESULTS_DIR/archive/$id-$(date -u +%Y%m%dT%H%M%SZ)"
    log "archived previous $id to $RESULTS_DIR/archive/"
  fi
  mkdir -p "$OUT"
  if [ ! -f "$OUT/notes.md" ]; then
    cat >"$OUT/notes.md" <<EOF
# Catatan $id

Anomali, run yang diulang, dan keputusan selama uji. Blok \`<!-- auto:... -->\`
diisi otomatis oleh \`wbotp-bench summarize\`; tulis catatan manual di luar blok itu.

EOF
  fi
  export RUN_ID OUT CDIR
}

# bench <args> — runs wbotp-bench in the tools container (named wbotp-bench so
# the CPU sampler can find it).
bench() {
  local name="${BENCH_NAME:-wbotp-bench}"
  docker rm -f "$name" >/dev/null 2>&1 || true # leftover from an interrupted run
  compose --profile tools run --rm -T --name "$name" bench "$@"
}

# write_env <extra -set args...> — env.md for the current run.
write_env() {
  local servers="$1" rpcs="$2"; shift 2
  local docker_v anvil_v helios_v
  docker_v=$(docker version --format '{{.Server.Version}}' 2>/dev/null || echo "?")
  anvil_v=$(docker exec wbotp-anvil anvil --version 2>/dev/null | head -1 || echo "tidak dipakai")
  helios_v=$(docker exec wbotp-helios helios --version 2>/dev/null | head -1 || echo "tidak dipakai")
  BENCH_NAME="wbotp-bench-env" bench env -out "$CDIR/env.md" -servers "$servers" -rpcs "$rpcs" \
    -set "Run ID=$RUN_ID" \
    -set "Commit testbed=$COMMIT" \
    -set "Host=$(uname -srm)" \
    -set "Docker=$docker_v" \
    -set "Anvil=$anvil_v ($FOUNDRY_IMAGE)" \
    -set "Helios=$helios_v" \
    -set "Chain Helios=$CHAIN" \
    -set "Upstream eksekusi=$EXEC_UPSTREAM" \
    -set "Upstream konsensus=$CONS_UPSTREAM" \
    -set "Batas CPU/memori=server 1 CPU/512 MB; Helios 1 CPU/512 MB; bench $BENCH_CPUS CPU/512 MB; anvil tanpa batas" \
    -set "Backend state=$STATE_BACKEND" \
    -set "Checkpoint Helios=${CHECKPOINT:-built-in} (${CHECKPOINT_CHECK:-n/a})" \
    -set "Batas percobaan=akun ${ATTEMPT_LIMIT_ACCOUNT:-0}, klien ${ATTEMPT_LIMIT_CLIENT:-0}, periode ${ATTEMPT_PERIOD:-15m} (0 = mati)" \
    "$@"
}

# CPU sampler around a measurement: start_sampler <containers>, stop_sampler.
start_sampler() {
  docker rm -f wbotp-sampler >/dev/null 2>&1 || true
  compose --profile tools run -d --rm --name wbotp-sampler bench \
    sample -out "$CDIR/cpu.csv" -containers "$1" >/dev/null
  log "CPU sampler started ($1)"
}

stop_sampler() {
  docker stop wbotp-sampler >/dev/null 2>&1 || true
}

summarize() {
  BENCH_NAME="wbotp-bench-sum" bench summarize "$1" -dir "$CDIR"
  log "done: $OUT/summary.md"
}
