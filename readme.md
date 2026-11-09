### B-OTP

Command to generate hash

`go run ./cmd/generateHash -secret "supersecret"`

Benchmark generateHash + /verify timings (defaults: 10 rounds x 10 samples, CSV output)

`go run ./cmd/benchmark -rounds 10 -iterations 10 -out benchmark_results.csv`

Run all benchmarks (single command)

`./benchmark-all.sh`

Runs `benchmark-otp.sh`, `benchmark-verify.sh` and `benchmark-cache.sh` in
sequence against a shared `benchmark-out/`. Output is echoed and also saved to
`benchmark-out/logs/<name>.log`; a failing benchmark does not stop the others and
the wrapper exits non-zero if any failed. `benchmark-out/benchmark_all_summary.csv`
records each benchmark's status and duration.

- `ONLY=cache ./benchmark-all.sh` — run a subset (comma-separated list).
- `CACHE_REPETITIONS=3 VERIFY_COOLDOWN=5 ./benchmark-all.sh` — per-benchmark
  overrides, prefixed with `OTP_`, `VERIFY_` or `CACHE_`; unprefixed vars apply to
  all three.

All base images are multi-arch, so this runs on arm64 too (e.g. a Raspberry Pi);
Helios ships an arm64 build that `Dockerfile.light-node` picks automatically.

Generate OTP benchmark (10 trusted nodes, 1 CPU / 512MB in Docker)

`./benchmark-otp.sh`

Uses 10 trusted Ethereum nodes, generates a random secret per iteration, fetches
the block at `latest - 3`, and generates an OTP. 110 iterations x 10 repetitions,
median recorded over iterations 11-110. Output: `benchmark-out/otp_benchmark.csv`
(columns: `iteration,node,block height,time taken (ms)`).

Derived metrics:
- Throughput (`otp_benchmark_summary.csv`) — median latency and OTP/min per
  repetition plus an overall row.
- Resources (`otp_benchmark_resources.csv`) — average/peak CPU usage (%), peak
  memory (MB), and the count of "too many requests" (429/rate-limit) errors.

Override defaults via env vars: `NODES`, `ITERATIONS` (110), `WARMUP` (10),
`REPETITIONS` (10), `OFFSET` (3), `COOLDOWN` (30, seconds between repetitions).
Run without Docker: `go run ./cmd/benchmark-otp`.

Verify OTP benchmark (anvil + local server, 1 CPU / 512MB in Docker)

`./benchmark-verify.sh`

Runs `anvil` in the background to simulate the chain, starts the server against
it, mines enough blocks to fill the 7-block cache, then generates 110 valid OTPs
(using the server's cached block hashes + its secret) and verifies them against
`/verify`. Only verification time is recorded; GC runs between repetitions.
Output: `benchmark-out/verify_benchmark.csv` (columns: `iteration,time taken (ms)`)
and `benchmark-out/verify_benchmark_summary.csv` (columns: `repetition,median (ms),
otp per minute,cpu (%),server memory (MB)`).

- `cpu (%)` is the container's total CPU usage (client + server processes; anvil
  is idle) read from the cgroup. It can exceed 100% because the client and server
  run concurrently on multiple cores — under the `--cpus=1` limit the excess is
  throttled (the workload is CPU-bound).
- `server memory (MB)` is the server process's resident set size.

Override defaults via env vars: `ITERATIONS` (110), `WARMUP` (10),
`REPETITIONS` (10), `SECRET` (supersecret), `COOLDOWN` (30, seconds between
repetitions). Run the client directly:
`go run ./cmd/benchmark-verify` (requires a running server + `-server-pid`).

Block caching benchmark (light node + local server, 1 CPU / 512MB in Docker)

`./benchmark-cache.sh`

Measures how long the authentication server takes to cache the latest block
hashes from a light node. Starts a Helios light node on a private docker network,
runs the server against it, and for each repetition performs `ITERATIONS`
`POST /cache` refreshes (each a full cache refresh), discarding the leading
`WARMUP` as warmup and measuring the rest, then sleeps `COOLDOWN` between
repetitions. A light node cannot be mined, so the chain advances on its own during
the cooldown.

Before each repetition it waits for the light node to settle (two consecutive
refreshes under 250 ms). A freshly started light node answers recently synced
blocks from memory but must prove older ones, so refreshes take seconds until it
has observed enough heads — roughly 90s on Sepolia — and no amount of
request-level warmup speeds that up, because the node caches blocks as new heads
arrive over time. Waiting it out keeps the measurement in steady state.
Output:
- `benchmark-out/cache_benchmark.csv` — raw per-iteration data, one row per
  measured iteration (columns: `iteration,time taken (ms)`), like
  `otp_benchmark.csv`.
- `benchmark-out/cache_benchmark_summary.csv` — one row per repetition plus an
  `overall` row (columns: `repetition,median (ms),refreshes per minute,cpu (%),
  server memory (MB)`).

- `time taken (ms)` is measured server-side inside the `/cache` handler, so it
  excludes HTTP overhead. Against a light node it is dominated by the node's own
  verification: blocks already synced as heads are answered from memory (~ms),
  older ones are proven against a trusted state root via EIP-2935 (~1s each).
- `cpu (%)` is the server container's CPU read from the cgroup; the light node
  runs in a separate container, so its CPU is not included.
- `server memory (MB)` is the server process's resident set size.

The run tolerates a flaky light node: each refresh is retried a few times before
failing, and the container is restarted automatically if it exits.

Override defaults via env vars: `REPETITIONS` (10), `ITERATIONS` (110, including
warmup), `WARMUP` (10), `MIN_BLOCKS` (7), `COOLDOWN` (30, seconds between
repetitions), `NETWORK` (sepolia), `EXECUTION_RPC`, `CONSENSUS_RPC`. The anvil +
local-server variant is still in the same image — run it with
`docker run --rm -v "$PWD/benchmark-out:/out" botp-cache-benchmark:latest`
(see `scripts/run-cache-benchmark.sh`). Run the client directly:
`go run ./cmd/benchmark-cache` (requires a running server + `-server-pid`); pass
`-mine=false` when the node cannot be mined, as with a light node.

Local light node (Sepolia testnet, Docker)

`./scripts/run-light-node.sh up` then point the server at it:

`ETH_RPC_URL=http://127.0.0.1:8545 go run .`

This runs [Helios](https://github.com/a16z/helios) — a light client that verifies
everything against the consensus layer and exposes a trusted JSON-RPC endpoint on
`8545` — so block hashes are cached from a locally verified node instead of a
shared public RPC. Geth can't do this: its light client (LES) was removed in
v1.14.

Run both the light node and the server in Docker instead:

`./scripts/run-light-node.sh stack`

The compose stack (`docker-compose.light-node.yml`) starts the light node and the
server with `ETH_RPC_URL=http://light-node:8545`, then:

- `curl -s localhost:8080/blocks | jq` — block hashes cached from the light node
- `curl -s -X POST localhost:8080/cache | jq` — force a refresh, returns
  `{ blocks, elapsed_ms }`

Script commands: `up` (default), `down`, `logs`, `status`, `build`, `stack`,
`stack-down`. Overridable env vars: `NETWORK` (sepolia), `EXECUTION_RPC`,
`CONSENSUS_RPC`, `RPC_PORT` (8545), `SERVER_PORT` (8080), `CHECKPOINT`,
`LOAD_EXTERNAL_FALLBACK`, `IMAGE`, `CONTAINER`, `BUILD` (auto/always/never).

Notes on the upstream endpoints (they matter — most public ones don't work):

- The execution RPC must answer `eth_getProof` for recent blocks, because Helios
  proves each block it serves. `ethereum-sepolia-rpc.publicnode.com` only answers
  for the head block, so it can't be used; the default is
  `https://sepolia.gateway.tenderly.co`.
- The consensus (beacon) RPC must serve `/eth/v1/beacon/light_client/bootstrap`.
  Publicnode and checkpoint-sync proxies serve `/light_client/*update` but not
  `/bootstrap`, which Helios needs at startup; the default is
  `http://unstable.sepolia.beacon-api.nimbus.team`.
- Helios' built-in checkpoints go stale and are then rejected, so the entrypoint
  fetches the latest finalized checkpoint from `CONSENSUS_RPC` on start. Set
  `CHECKPOINT=0x...` to pin your own.
- Verification is entirely the light node's job. The server only issues seven
  `eth_getBlockByNumber` calls and keeps the returned hashes; it does no
  cryptography. Helios answers blocks it has already synced as heads straight
  from memory (a few ms) and proves older ones against a trusted state root via
  the EIP-2935 history contract (~1s each, with an upstream `eth_getProof`). So
  a cold 7-block refresh takes a few seconds (`/cache` reports the exact
  `elapsed_ms`) and gets faster as the light node accumulates recent blocks.

Experiments R1–R9 (paper re-run)

See [experiments/README.md](experiments/README.md): `./experiments/run-all.sh`
writes `results/R{n}/{env.md,raw.csv,summary.md,notes.md}`. The scripts above
are the original benchmarks and are kept for reference.

Available Endpoints

POST `/verify` - `{ "account": "", "otp": "" }`; returns `valid`, `reason`
(`no_match`, `replay`, `stale_cache`), `height`, `tip`, `cache_age_ms`,
`handler_ms`. Without `account` the master secret is used.

GET `/blocks` - cached blocks as `{ height, hash }`, plus `tip` and `cache_age_ms`

POST `/cache` - force a block-hash cache refresh; returns `{ blocks, tip, elapsed_ms, attempts, parent_mismatches }`

GET `/status` - version and configuration

GET/POST `/admin/config` - runtime configuration (only with `ADMIN_API=1`)

Server configuration (env): `ETH_RPC_URL`, `WINDOW` (7), `MASTER_SECRET`,
`CACHE_MAX_AGE` (36s, 0 = off), `CACHE_POLL_INTERVAL` (10s), `REPLAY_CHECK` (1),
`STATE_BACKEND` (memory|redis), `REDIS_ADDR`, `REFRESH_ATTEMPTS` (3),
`ADMIN_API`, `VERIFY_LOG`, `TLS_CERT`/`TLS_KEY`, `LISTEN_ADDR`.