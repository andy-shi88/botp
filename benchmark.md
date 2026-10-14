benchmark should consist of 3 sections:

- Generate OTP

set 10 trusted ethereum nodes. 
We will randomly generate secret (no need to sync with server in this benchmark).
We will fetch latest - 3 height of the block and generate OTP based on the block hash and respective random secret.
We will do this 110 iteration 10 repetitions and record the median time taken to generate OTP for iter 11 - 110. Switch between different nodes for each iteration.
Output the results in CSV format with columns: iteration, node, block height, time taken (ms).

- Verify OTP

take incoming OTP and verify it against the server. 
We will generate 110 otp with different secrets and verify them against the server. We'll only record time for verification, not generation.
Run gc and repeat 10 repetitions.
We don't need to switch between different nodes for this benchmark since we are caching the block hash on the server side.
We'll run anvil node in the background to simulate the blockchain node, then our server cache block from it, we'll wait until at least 7 blocks are generated before we start the benchmark.
record the median time taken to verify OTP for iter 11 - 110.
record the cpu and memory usage for each repetition.

- Authentication Server Block Caching

we will measure the time taken for the authentication server to cache the block hash from the blockchain node.
We will run the anvil node in the background and wait until at least 7 blocks are generated before we start the benchmark.
We will record the time taken to cache the block hash for each repetition and output the results in CSV format with columns: repetition, time taken (ms), cpu usage, memory usage.