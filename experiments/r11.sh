#!/usr/bin/env bash
# R11 — lifecycle of the consumed state: server restart, store restart, store
# rollback, two replicas. Runs one condition per stack configuration.
#   R11_CONDS=memory-nofloor,memory-floor,redis-nodurable-floor,redis-durable-nofloor,redis-durable-floor
# Extra args go to every `wbotp-bench r11` call (e.g. -trials 5).
source "$(dirname -- "$0")/lib.sh"
trap 'down_all' EXIT
prepare_dir R11
R11_CONDS="${R11_CONDS:-memory-nofloor,memory-floor,redis-nodurable-floor,redis-durable-nofloor,redis-durable-floor}"

run_cond() {
  local cond="$1" backend="$2" floor="$3" aof="$4" tests="$5" replica="$6"; shift 6
  export STATE_BACKEND="$backend" STARTUP_FLOOR="$floor" REDIS_APPENDONLY="$aof"
  local p
  p="$(profiles_anvil)"
  [ "$replica" = 1 ] && p="$p --profile replica"
  log "R11 condition $cond (backend=$backend floor=$floor appendonly=$aof replica=$replica)"
  # shellcheck disable=SC2086
  compose $p up -d --force-recreate --wait --wait-timeout 300
  write_env "http://wbotp-server:8080" "anvil=http://wbotp-anvil:8545" -set "Kondisi R11=$cond" \
    -set "Startup floor=$floor" -set "Redis appendonly=$aof (appendfsync always)"
  bench r11 -dir "$CDIR" -run-id "$RUN_ID" -cond "$cond" -tests "$tests" "$@"
  # shellcheck disable=SC2086
  compose --profile anvil --profile redis --profile replica down --remove-orphans >/dev/null 2>&1 || true
}

for cond in ${R11_CONDS//,/ }; do
  case "$cond" in
    memory-nofloor) run_cond "$cond" memory 0 yes restart 0 "$@" ;;
    memory-floor) run_cond "$cond" memory 1 yes restart 0 "$@" ;;
    redis-nodurable-floor) run_cond "$cond" redis 1 no store_restart 0 "$@" ;;
    redis-durable-nofloor) run_cond "$cond" redis 0 yes restart,store_restart,rollback_restart 0 "$@" ;;
    redis-durable-floor) run_cond "$cond" redis 1 yes restart,store_restart,rollback_restart,rollback_live,replica_concurrent,replica_seq 1 "$@" ;;
    *) echo "unknown condition $cond" >&2; exit 1 ;;
  esac
done
summarize r11
