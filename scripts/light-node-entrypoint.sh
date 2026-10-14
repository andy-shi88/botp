#!/bin/sh
# Entrypoint for the Helios light node image (Dockerfile.light-node).
#
# Everything is configured through environment variables so the image can be
# driven from `docker run`, docker compose, or scripts/run-light-node.sh without
# duplicating CLI flags. Any arguments passed after the image name are appended
# to the generated command line, which lets compose override individual flags.
set -eu

# Defaults target Sepolia. The execution endpoint must serve eth_getProof for
# recent blocks (Helios proves block data against the execution state), and the
# consensus endpoint must serve the *full* beacon light-client API, including
# /light_client/bootstrap. Many public endpoints fall short: publicnode's
# eth_getProof only answers for the head block, and publicnode/checkpoint-sync
# beacon nodes serve /light_client/*update but not /bootstrap, which Helios
# needs to start. The Tenderly RPC and the Nimbus beacon endpoint below work.
NETWORK="${NETWORK:-sepolia}"
EXECUTION_RPC="${EXECUTION_RPC:-https://sepolia.gateway.tenderly.co}"
CONSENSUS_RPC="${CONSENSUS_RPC:-http://unstable.sepolia.beacon-api.nimbus.team}"
RPC_BIND="${RPC_BIND:-0.0.0.0}"
RPC_PORT="${RPC_PORT:-8545}"
DATA_DIR="${DATA_DIR:-/data}"

# The weak-subjectivity checkpoint is the root of trust, so it must be the block
# root of the first block of a *finalized* epoch. Helios ships built-in
# checkpoints but they go stale (and are then rejected by the consensus node),
# so unless one is supplied we ask the consensus node for its latest finalized
# checkpoint. Helios caches it under DATA_DIR for subsequent restarts.
fetch_finalized_checkpoint() {
  response=$(curl -fsS -m 20 "$1/eth/v1/beacon/states/finalized/finality_checkpoints" 2>/dev/null) || return 1
  printf '%s' "$response" \
    | tr -d ' \n' \
    | grep -o '"finalized":{[^}]*}' \
    | grep -o '0x[0-9a-fA-F]\{64\}'
}

if [ -z "${CHECKPOINT:-}" ]; then
  echo "==> querying latest finalized checkpoint from $CONSENSUS_RPC" >&2
  CHECKPOINT=$(fetch_finalized_checkpoint "$CONSENSUS_RPC" || true)
  if [ -z "$CHECKPOINT" ]; then
    echo "==> could not resolve a fresh checkpoint, relying on Helios built-in default" >&2
  else
    echo "==> using finalized checkpoint $CHECKPOINT" >&2
  fi
fi

# Optional flags are prepended to any arguments the caller supplied. Ordering
# puts CHECKPOINT before the caller's args so an explicit --checkpoint wins.
if [ "${LOAD_EXTERNAL_FALLBACK:-0}" = "1" ]; then
  set -- --load-external-fallback "$@"
fi

if [ -n "${CHECKPOINT:-}" ]; then
  set -- --checkpoint "$CHECKPOINT" "$@"
fi

set -- ethereum \
  --network "$NETWORK" \
  --execution-rpc "$EXECUTION_RPC" \
  --consensus-rpc "$CONSENSUS_RPC" \
  --rpc-bind-ip "$RPC_BIND" \
  --rpc-port "$RPC_PORT" \
  --data-dir "$DATA_DIR" \
  "$@"

# Helios binds several CLI options to environment variables of the same name
# (e.g. LOAD_EXTERNAL_FALLBACK, CHECKPOINT, EXECUTION_RPC). Since every option
# has already been forwarded as an explicit flag above, clear them so clap does
# not parse them a second time: an empty CHECKPOINT or LOAD_EXTERNAL_FALLBACK=0
# would otherwise be rejected as an invalid option value.
unset NETWORK EXECUTION_RPC CONSENSUS_RPC VERIFIABLE_API CHECKPOINT \
  RPC_PORT RPC_BIND_IP DATA_DIR FALLBACK LOAD_EXTERNAL_FALLBACK \
  STRICT_CHECKPOINT_AGE 2>/dev/null || true

echo "==> helios $*" >&2
exec helios "$@"
