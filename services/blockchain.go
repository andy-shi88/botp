package services

import (
	"encoding/json"
	"log"
	"net/http"
	"time"
)

type Blockchain struct {
}

func NewBlockchain() *Blockchain {
	return &Blockchain{}
}

func (b *Blockchain) StartCron() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		b.checkForConfirmations()
	}
}

func (b *Blockchain) checkForConfirmations() {
	// TODO: fill in logic later
	log.Println("cron tick every 30 seconds")
}

type verifyRequest struct {
	Hash string `json:"hash"`
}

func (b *Blockchain) Verify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req verifyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Hash == "" {
		http.Error(w, "hash is required", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"hash": req.Hash, "valid": true})
}
