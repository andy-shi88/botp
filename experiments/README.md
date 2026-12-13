# Experiments R1–R13

Harness for the re-run listed in `to-run.md` of the paper repo. Each experiment
writes `results/R{n}/` in the agreed layout:

```
results/R{n}/
  env.md       run environment (commit, versions, limits, w, c, backend)
  raw.csv      one row per iteration: run_id,rep,iter,op,chain,node,outcome,reason,latency_ms,ts + extras
  summary.md   tables in the to-run.md format, header with run id/commit/w/c/chain/conclusion
  notes.md     hand-written notes; <!-- auto:... --> blocks are filled by the summarizer
  *.csv *.svg  experiment-specific files (cpu_phase.csv, refresh.csv, events.csv, figures, ...)
```

`outcome` is `accept`/`reject` for logins and `ok`/`fail` for operations that
do not go through `/verify` (OTP generation in R9, client-side generation
failures in R5). `reason` is empty on success, otherwise `no_match`, `replay`,
`stale_cache`, `error`, `timeout`, `http_429` (or `client_overload` in R8).

## Running

Requirements: Docker (with Compose v2), internet access for R2 (refresh part),
R4, R5, R6 and R9.

```sh
./experiments/run-all.sh                 # build images, run r1 … r9
ONLY=r1,r3,r7 ./experiments/run-all.sh   # anvil-only subset (no internet needed)
./experiments/r4.sh -trials 20           # one experiment; extra args go to wbotp-bench
```

| Script | Needs | Default size | Rough duration |
|---|---|---|---|
| `r1.sh` | anvil | 100 + 100×100 + 30 trials | ~8 min |
| `r2.sh` | anvil + Helios | 10×110 iterations × 3 paths; refresh 10×110 back-to-back + 3×110 at 12 s | ~1.5 h |
| `r3.sh` | anvil | 6 w × 9 δ × 100 trials | ~5 min |
| `r4.sh` | Helios + public nodes | 6 delays × 200 × 2 schemes, 10 workers | ~2.5 h |
| `r5.sh` | Helios + docker socket | 4 scenarios × (2 + 5 + ≤15 min) | ~1–1.5 h |
| `r6.sh` | Helios + public nodes | 100 codes, 10 at a time | ~10 min |
| `r7.sh` | anvil | 4 depths × 20 trials × 2 tests | ~3 min |
| `r8.sh` | anvil | stages of 60 s until p95 > limit | ~10 min |
| `r9.sh` | public nodes | 10×110 iterations | ~15 min |
| `r10.sh` | anvil | 2 conditions × stalls of ≤10 min + clock offsets | ~40 min |
| `r11.sh` | anvil + Redis | 5 stack conditions × 20 trials | ~30 min |
| `r12.sh` | anvil | brute force 2 min unlimited + 5 × 60 s limited; DoS 4 × 2 min | ~15 min |
| `r13.sh` | anvil | TOTP/WB-OTP: 15 client skews + 11 server skews × 100 × 2; HOTP 8 × 100; lifetime ≤10 min | ~25 min |
| `remote/r4-remote.sh` | servers on a remote VM (`remote/server-up.sh`) + public nodes | as r4 | ~1.5 h (6 delays), ~2.5 h (10 delays) |

Common variables (see `lib.sh`): `CHAIN=mainnet|sepolia`,
`STATE_BACKEND=memory|redis`, `CACHE_MAX_AGE=36s`, `CACHE_POLL_INTERVAL=10s`,
`RESULTS_DIR`, `FRESH=0` (append instead of archiving the previous run),
`KEEP_UP=1`, `CHECKPOINT=0x…`, `FOUNDRY_IMAGE=ghcr.io/foundry-rs/foundry:<tag>`
(pin the anvil version), `BENCH_CPUS`.

A summary can always be rebuilt from the raw data:

```sh
docker compose -f experiments/compose.yml --profile tools run --rm bench summarize r3 -dir /results/R3
```

## Review-7 additions

**Attempt limit (R12).** The server reserves one attempt per account and per
(account, client) before it compares a code, refunds it on accept, and answers
`locked` (with `retry_after_ms` and `Retry-After`) once a key reaches its limit
for the current period. Env: `ATTEMPT_LIMIT_ACCOUNT` (10), `ATTEMPT_LIMIT_CLIENT`
(5), `ATTEMPT_PERIOD` (15m); 0 disables a limit. The binary defaults to on; the
testbed compose defaults to off so that R1–R11 reproduce the recorded runs, and
`r4.sh`/`r5.sh`/`r6.sh` turn the production values on (`limiter_on` in
`lib.sh`). The counters live in the consumed-state backend, so replicas on one
Redis share them. The client is the TCP peer address, or `X-Client-ID` when
`TRUST_CLIENT_HEADER=1` (testbed only). `./experiments/r12.sh` measures the
unlimited guessing rate and forgeries, the cap per period, and the lockout DoS.

**Algorithm 3 fixes.** A compare-and-set that loses against a concurrent accept
of a lower height is retried (`cas_retries` in the response) instead of being
reported as `replay`. The scan already checked every candidate; a digit match on
a consumed block does not hide a valid newer one (unit test).

**`/ready`.** 200 only when the view is live and fresh and the tip exceeds the
startup floor by `READY_OFFSET` (= c, default 3); 503 otherwise. Use it as the
load balancer's readiness probe.

**TOTP/HOTP baseline (R13).** `/verify/totp` (RFC 6238, 30-s step, ±`TOTP_WINDOW`
steps, one-time use per step) and `/verify/hotp` (RFC 4226, look-ahead
`HOTP_LOOKAHEAD`, counter resync) on the same server, secret, HMAC-SHA-512,
truncation, store and limiter as WB-OTP. `./experiments/r13.sh` sweeps client and
server clock skew, HOTP desync, and the lifetime of a captured unused code.

**Redundant providers.** `EXEC_UPSTREAM` and `CONS_UPSTREAM` accept a
comma-separated list; each rpcproxy then fails over in list order on a transport
error, a per-try timeout (`UPSTREAM_TIMEOUT`, 5s), HTTP 429 or 5xx, and skips a
failed upstream for `FAILOVER_COOLDOWN` (30s). Helios still sees one URL per
role. R5 scenarios `exec0`, `exec1`, `cons0`, `cons1` cut one upstream of a role:

```sh
EXEC_UPSTREAM=https://mainnet.gateway.tenderly.co,https://ethereum-rpc.publicnode.com \
CONS_UPSTREAM=http://unstable.mainnet.beacon-api.nimbus.team,https://<second beacon API> \
  ./experiments/r5.sh -scenarios exec0,cons0,exec,consensus
```

**Checkpoint cross-check.** `resolve_checkpoint` takes the finalized root from
the first consensus source and, with `CHECKPOINT_CROSSCHECK=1` (default), asks
every other source (the other consensus upstreams and the checkpoint-sync
providers) whether it knows the root as canonical, or has the same root for the
same finalized epoch. A contradiction stops the run; the result is written to
`env.md` (`Checkpoint Helios`). `CHECKPOINT=0x…` pins a root.

**Second site (M4).** `remote/server-up.sh` on a VM starts Helios and both
servers over TLS (admin API off, client header untrusted, NTP checked);
`remote/r4-remote.sh` on the client runs R4 against them. See
`remote/README.md`. The longer input delays (review 7, m3) are only flags:
`-delays 0,5,10,20,30,45,60,75,90,120` for `r4.sh` or `r4-remote.sh`.

**Admin token.** With `ADMIN_TOKEN` set, `/admin/config` requires
`Authorization: Bearer <token>`; `wbotp-bench` sends `ADMIN_TOKEN` from its env.

## Testbed

`compose.yml` profiles:

- `anvil`: anvil + `wbotp-server` (admin API on, port 8080 published).
- `redis`: Redis for `STATE_BACKEND=redis`.
- `light`: Helios (0.12.0, `Dockerfile.light-node`) behind two `rpcproxy`
  instances (`wbotp-exec-proxy`, `wbotp-cons-proxy`), and two servers on it:
  `wbotp-server-light` (w=7) and `wbotp-server-botp` (w=1, the bOTP setting).
  Helios and the light servers are on an `internal` network, so all of their
  outbound traffic goes through the proxies. R2 reads the proxy logs to see what
  a refresh fetches upstream; R5 tells a proxy to drop traffic to cut one
  dependency.
- `tools`: `wbotp-bench` (experiment client, CPU sampler, env writer).

## Server changes (R0)

- Cache holds `(height, hash)`; `/blocks` returns `{tip, window, cache_age_ms, blocks:[{height,hash}]}`.
- Per-account consumed state: only candidates with `height > last` match, then
  `last` is advanced with an atomic compare-and-set; a lost CAS is `replay`.
  Backends: `memory` (default) and `redis` (Lua CAS). Account secrets are
  `HMAC-SHA256(MASTER_SECRET, account)`; the empty account keeps the old
  single-secret behaviour.
- Refresh checks `ParentHash` continuity top-down and retries on a mismatch
  (`REFRESH_ATTEMPTS`, default 3); the old cache is kept on failure.
- `CACHE_MAX_AGE` (default 36 s): `/verify` answers `stale_cache` if the last
  successful sync with the node is older.
- `/verify` takes `{account, otp}` and returns `valid, reason, height, tip,
  window, cache_age_ms, handler_ms` (+ `Server-Timing` header). `VERIFY_LOG=1`
  logs each decision.
- `/status` reports version and configuration; `/admin/config` (only with
  `ADMIN_API=1`) changes `window`, `frozen`, `max_cache_age_ms`,
  `replay_check`, `refresh_step_delay_ms` at runtime for the experiments.
- Optional TLS: `TLS_CERT` + `TLS_KEY`.

## Known limitation surfaced by R7

A depth-1 reorg that lands after the refresh has fetched the tip replaces only
the tip; the remaining parent links are intact, so the parent-hash check cannot
see it and the cache keeps the orphaned tip until the next refresh. R7 reports
this in the "cache konsisten" column.
