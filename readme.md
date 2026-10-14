### B-OTP

Command to generate hash

`go run ./cmd/generateHash -secret "supersecret"`

Benchmark generateHash + /verify timings (defaults: 10 rounds x 10 samples, CSV output)

`go run ./cmd/benchmark -rounds 10 -iterations 10 -out benchmark_results.csv`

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

Block caching benchmark (anvil + local server, 1 CPU / 512MB in Docker)

`./benchmark-cache.sh`

Measures how long the authentication server takes to cache the latest block
hashes from the blockchain node. Runs `anvil` in the background, mines enough
blocks to fill the 7-block cache, starts the server against it, then for each
repetition mines one block and calls `POST /cache`, which forces a full cache
refresh and returns the server-side elapsed time. CPU and memory are read from
the server process/container for each repetition.
Output: `benchmark-out/cache_benchmark.csv` (columns: `repetition,time taken (ms),
cpu usage (%),memory usage (MB)`).

- `time taken (ms)` is measured server-side inside the `/cache` handler, so it
  excludes HTTP overhead and reflects only the block-cache refresh.
- `cpu usage (%)` is the container's total CPU usage read from the cgroup (the
  client's own overhead is negligible over the refresh window).
- `memory usage (MB)` is the server process's resident set size.

Override defaults via env vars: `REPETITIONS` (10), `WARMUP` (3),
`MIN_BLOCKS` (7), `COOLDOWN` (5, seconds between repetitions). Run the client
directly: `go run ./cmd/benchmark-cache` (requires a running server +
`-server-pid`); pass `-mine=false` to skip mining a block per repetition.

Available Endpoints

POST `/verify` - { otp: "" } for verifying 6-digit OTP

GET `/blocks` - for checking current available block hashes cached

POST `/cache` - force a block-hash cache refresh; returns { blocks, elapsed_ms }