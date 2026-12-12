package main

import (
	"log"
	"net/http"
	"os"
	"time"

	"andy-shi88/botp/services"
)

const listenEnvVar = "LISTEN_ADDR"

// version is set at build time: -ldflags "-X main.version=<commit>".
var version = "dev"

func main() {
	services.Version = version

	bc, err := services.NewBlockchain()
	if err != nil {
		log.Fatalf("failed to init blockchain client: %v", err)
	}

	go bc.StartCron()

	mux := http.NewServeMux()
	mux.HandleFunc("/verify", bc.Verify)
	// Baselines on the same server, secret, store and limiter (R13).
	mux.HandleFunc("/verify/totp", bc.VerifyTOTP)
	mux.HandleFunc("/verify/hotp", bc.VerifyHOTP)
	mux.HandleFunc("/ready", bc.Ready)
	mux.HandleFunc("/blocks", bc.GetBlocks)
	mux.HandleFunc("/cache", bc.Cache)
	mux.HandleFunc("/status", bc.Status)
	if os.Getenv("ADMIN_API") == "1" {
		mux.HandleFunc("/admin/config", bc.AdminConfig)
		log.Printf("admin API enabled at /admin/config")
	}

	addr := os.Getenv(listenEnvVar)
	if addr == "" {
		addr = ":8080"
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// TLS is optional: set TLS_CERT and TLS_KEY (R8 runs with and without it).
	cert, key := os.Getenv("TLS_CERT"), os.Getenv("TLS_KEY")
	if cert != "" && key != "" {
		log.Printf("server listening on %s (TLS)", addr)
		log.Fatal(srv.ListenAndServeTLS(cert, key))
	}
	log.Printf("server listening on %s", addr)
	log.Fatal(srv.ListenAndServe())
}
