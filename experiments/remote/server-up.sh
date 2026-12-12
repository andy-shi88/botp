#!/usr/bin/env bash
# Second site, step 1 — run ON THE REMOTE VM. Starts Helios behind the
# rpcproxies and both auth servers (w=7 and w=1) published over TLS.
#
#   WBOTP_PUBLIC_HOST=<vm-dns-or-ip> ./experiments/remote/server-up.sh
#
# Optional: EXEC_UPSTREAM=a,b CONS_UPSTREAM=c,d for redundant providers,
# BOTP_POLL_INTERVAL=1s for the shared-source variant, WBOTP_PORT/WBOTP_BOTP_PORT.
# Stop with: docker compose -f experiments/compose.yml -f experiments/remote/compose.remote.yml --profile light down
source "$(dirname -- "$0")/../lib.sh"
: "${WBOTP_PUBLIC_HOST:?set WBOTP_PUBLIC_HOST to the public DNS name or IP of the VM}"
limiter_on
export TRUST_CLIENT_HEADER=0
# The servers face the internet: never run them with the public default secret.
: "${MASTER_SECRET:?set MASTER_SECRET (e.g. openssl rand -hex 32) and use the same value for r4-remote.sh}"
[ "$MASTER_SECRET" != "supersecret" ] || { echo "error: MASTER_SECRET must not be the public default" >&2; exit 1; }
export MASTER_SECRET

# The server clock enters A, L_max and epsilon: refuse to start unsynchronized.
if command -v timedatectl >/dev/null 2>&1; then
  sync=$(timedatectl show -p NTPSynchronized --value 2>/dev/null || echo unknown)
  log "NTP synchronized: $sync"
  [ "$sync" = "yes" ] || { echo "error: server clock not NTP-synchronized" >&2; exit 1; }
fi

build_images
BENCH_NAME=wbotp-bench-cert bench gencert -dir /results/_tls -hosts "localhost,127.0.0.1,$WBOTP_PUBLIC_HOST"
resolve_checkpoint || exit 1
log "starting Helios + servers for remote clients (this can take a few minutes)"
docker compose -f "$EXP_DIR/compose.yml" -f "$EXP_DIR/remote/compose.remote.yml" --profile light \
  up -d --wait --wait-timeout 1200

# Record the server side of the environment for the client's env.md.
{
  echo "# Server site"
  echo
  echo "- Host: $(uname -srm), $(hostname)"
  echo "- Public host: $WBOTP_PUBLIC_HOST"
  echo "- Commit testbed: $COMMIT"
  echo "- Upstream eksekusi: $EXEC_UPSTREAM"
  echo "- Upstream konsensus: $CONS_UPSTREAM"
  echo "- Checkpoint Helios: ${CHECKPOINT:-built-in} (${CHECKPOINT_CHECK:-n/a})"
  echo "- Batas percobaan: akun $ATTEMPT_LIMIT_ACCOUNT, klien $ATTEMPT_LIMIT_CLIENT, periode $ATTEMPT_PERIOD"
  echo "- Started: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  command -v chronyc >/dev/null 2>&1 && { echo; echo '```'; chronyc tracking; echo '```'; }
} >"$RESULTS_DIR/server-site.md"
log "servers up: https://$WBOTP_PUBLIC_HOST:${WBOTP_PORT:-8443} (w=7), https://$WBOTP_PUBLIC_HOST:${WBOTP_BOTP_PORT:-8444} (w=1)"
log "copy $RESULTS_DIR/server-site.md to the client, then run experiments/remote/r4-remote.sh there"
