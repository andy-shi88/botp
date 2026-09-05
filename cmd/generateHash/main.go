package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/ethereum/go-ethereum/common"

	"andy-shi88/botp/services"
)

func main() {
	secret := flag.String("secret", "", "secret value used when hashing")
	blockHash := flag.String("blockHash", "", "ethereum block hash (hex, with or without 0x prefix)")
	flag.Parse()

	if *secret == "" || *blockHash == "" {
		fmt.Fprintln(os.Stderr, "usage: generateHash -secret <secret> -blockHash <0x...>")
		os.Exit(1)
	}

	fmt.Println(services.HashBlock(common.HexToHash(*blockHash), *secret))
}
