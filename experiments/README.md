# Experiments R1–R9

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

Common variables (see `lib.sh`): `CHAIN=mainnet|sepolia`,
`STATE_BACKEND=memory|redis`, `CACHE_MAX_AGE=36s`, `CACHE_POLL_INTERVAL=10s`,
`RESULTS_DIR`, `FRESH=0` (append instead of archiving the previous run),
`KEEP_UP=1`, `CHECKPOINT=0x…`, `FOUNDRY_IMAGE=ghcr.io/foundry-rs/foundry:<tag>`
(pin the anvil version), `BENCH_CPUS`.

A summary can always be rebuilt from the raw data:

```sh
docker compose -f experiments/compose.yml --profile tools run --rm bench summarize r3 -dir /results/R3
```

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
