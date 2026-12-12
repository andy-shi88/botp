#!/usr/bin/env bash
# Second site, step 2 — run ON THE CLIENT (e.g. the laptop), against servers
# started with server-up.sh on a remote VM. Same trials as r4.sh, but the
# client and the servers are on different networks.
#
#   WBOTP_HOST=<vm-dns-or-ip> ./experiments/remote/r4-remote.sh
#   WBOTP_HOST=... ./experiments/remote/r4-remote.sh -delays 0,5,10,20,30,45,60,75,90,120
#
# SERVER_SITE_MD=path/to/server-site.md is appended to env.md if given.
# MASTER_SECRET must equal the one server-up.sh was started with (the servers
# face the internet, so do not use the public default).
# Results go to results/R4-remote (R4_ID overrides the directory name).
source "$(dirname -- "$0")/../lib.sh"
: "${WBOTP_HOST:?set WBOTP_HOST to the VM running server-up.sh}"
W="https://$WBOTP_HOST:${WBOTP_PORT:-8443}"
B="https://$WBOTP_HOST:${WBOTP_BOTP_PORT:-8444}"
prepare_dir "${R4_ID:-R4-remote}"
compose --profile tools build bench
write_env "$W,$B" "" -set "c=3 (WB-OTP), 0 (bOTP)" \
  -set "Lokasi=klien: $(hostname); server: $WBOTP_HOST (jaringan berbeda)" \
  -set "Transport=HTTPS (TLS 1.3) melalui internet"
if [ -n "${SERVER_SITE_MD:-}" ] && [ -f "$SERVER_SITE_MD" ]; then
  { echo; cat "$SERVER_SITE_MD"; } >>"$OUT/env.md"
fi
: "${MASTER_SECRET:?set MASTER_SECRET to the secret server-up.sh was started with}"
bench r4 -dir "$CDIR" -run-id "$RUN_ID" -chain "$CHAIN" -master-secret "$MASTER_SECRET" -wbotp-server "$W" -botp-server "$B" "$@"
summarize r4
