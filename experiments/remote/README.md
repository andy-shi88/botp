# Second-site run (review 7, M4)

Client and servers on different networks: Helios and both auth servers on a
cloud VM, the R4 client (public RPC nodes, code generation, submission) on the
laptop.

## VM

- 2 vCPU, 4 GB, Docker with Compose v2, a region far from the client.
- NTP synchronized (`timedatectl` must report `NTPSynchronized=yes`;
  `server-up.sh` refuses to start otherwise). The server clock enters A, L_max
  and epsilon.
- Firewall: allow TCP 8443 and 8444 **only from the client's public IP**. The
  admin API is off in this setup, but `/blocks`, `/status` and `/cache` are
  unauthenticated.

```sh
git clone <repo> && cd botp
WBOTP_PUBLIC_HOST=<vm-dns-or-ip> ./experiments/remote/server-up.sh
# redundant providers at the same time (M4b):
# EXEC_UPSTREAM=a,b CONS_UPSTREAM=c,d WBOTP_PUBLIC_HOST=... ./experiments/remote/server-up.sh
scp results/server-site.md <laptop>:...
```

## Client

```sh
WBOTP_HOST=<vm-dns-or-ip> SERVER_SITE_MD=./server-site.md \
  ./experiments/remote/r4-remote.sh -delays 0,5,10,20,30,45,60,75,90,120
```

Results: `results/R4-remote/` (`summary.md`, `raw.csv`, `env.md` with both
sites). `verify_ms` now includes the WAN round trip; `delta` is computed as in
R4 from the client tip and the server's `tip`.

## Teardown

```sh
docker compose -f experiments/compose.yml -f experiments/remote/compose.remote.yml --profile light down
```
