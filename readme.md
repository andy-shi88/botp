### B-OTP

Command to generate hash

`go run ./cmd/generateHash -secret "supersecret"`

Benchmark generateHash + /verify timings (defaults: 10 rounds x 10 samples, CSV output)

`go run ./cmd/benchmark -rounds 10 -iterations 10 -out benchmark_results.csv`

Available Endpoints

POST `/verify` - { otp: "" } for verifying 6-digit OTP

GET `/blocks` - for checking current available block hashes cached