package main

import (
	"flag"
	"fmt"
	"os"

	"andy-shi88/botp/services"
)

func main() {
	secret := flag.String("secret", "", "secret value used when hashing")
	flag.Parse()

	if *secret == "" {
		fmt.Fprintln(os.Stderr, "usage: generateHash -secret <secret>")
		os.Exit(1)
	}

	blockHash, err := services.LatestBlockHash()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to fetch latest block hash:", err)
		os.Exit(1)
	}

	fmt.Println(services.HashToTOTP(blockHash, *secret))
}
