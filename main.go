package main

import (
	"log"
	"net/http"
	"os"

	"andy-shi88/botp/services"
)

const listenEnvVar = "LISTEN_ADDR"

func main() {
	bc, err := services.NewBlockchain()
	if err != nil {
		log.Fatalf("failed to init blockchain client: %v", err)
	}

	go bc.StartCron()

	http.HandleFunc("/verify", bc.Verify)
	http.HandleFunc("/blocks", bc.GetBlocks)
	http.HandleFunc("/cache", bc.Cache)

	addr := os.Getenv(listenEnvVar)
	if addr == "" {
		addr = ":8080"
	}

	log.Printf("server listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
