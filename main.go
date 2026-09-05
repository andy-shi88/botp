package main

import (
	"log"
	"net/http"

	"andy-shi88/botp/services"
)

func main() {
	bc := services.NewBlockchain()

	go bc.StartCron()

	http.HandleFunc("/verify", bc.Verify)

	log.Println("server listening on :8080")
	log.Fatal(http.ListenAndServe(":8080", nil))
}
