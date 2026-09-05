package main

import (
	"log"
	"net/http"

	"andy-shi88/botp/services"
)

func main() {
	bc, err := services.NewBlockchain()
	if err != nil {
		log.Fatalf("failed to init blockchain client: %v", err)
	}

	go bc.StartCron()

	http.HandleFunc("/verify", bc.Verify)
	http.HandleFunc("/blocks", bc.GetBlocks)

	log.Println("server listening on :8080")
	log.Fatal(http.ListenAndServe(":8080", nil))
}
