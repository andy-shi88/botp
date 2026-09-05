### B-OTP

Command to generate hash

`go run ./cmd/generateHash -secret "supersecret"`

Available Endpoints

POST `/verify` - { hash: "" } for verifying hash

GET `/blocks` - for checking current available block hashes cached