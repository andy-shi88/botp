package services

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

const (
	blockCacheSize = 7
	defaultRPCURL  = "https://ethereum-rpc.publicnode.com"
	rpcEnvVar      = "ETH_RPC_URL"
	startupTimeout = 10 * time.Second
	secretValue    = "supersecret"
)

type Blockchain struct {
	client *ethclient.Client

	mu         sync.RWMutex
	blockCache []common.Hash
}

func dialRPC() (*ethclient.Client, error) {
	rpcURL := os.Getenv(rpcEnvVar)
	if rpcURL == "" {
		rpcURL = defaultRPCURL
	}

	return ethclient.Dial(rpcURL)
}

func LatestBlockHash() (common.Hash, error) {
	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()

	client, err := dialRPC()
	if err != nil {
		return common.Hash{}, err
	}
	defer client.Close()

	header, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return common.Hash{}, err
	}
	return header.Hash(), nil
}

func BlockHashFromLatest(number int64) (common.Hash, error) {
	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()

	client, err := dialRPC()
	if err != nil {
		return common.Hash{}, err
	}
	defer client.Close()

	latest, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return common.Hash{}, err
	}

	target := new(big.Int).Sub(latest.Number, big.NewInt(number))
	if target.Sign() < 0 {
		target.SetInt64(0)
	}

	header, err := client.HeaderByNumber(ctx, target)
	if err != nil {
		return common.Hash{}, err
	}
	return header.Hash(), nil
}

func BlockHashFromLatestWithClient(client *ethclient.Client, number int64) (common.Hash, int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()

	latest, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return common.Hash{}, 0, err
	}

	target := new(big.Int).Sub(latest.Number, big.NewInt(number))
	if target.Sign() < 0 {
		target.SetInt64(0)
	}

	header, err := client.HeaderByNumber(ctx, target)
	if err != nil {
		return common.Hash{}, 0, err
	}
	return header.Hash(), header.Number.Int64(), nil
}

func NewBlockchain() (*Blockchain, error) {
	client, err := dialRPC()
	if err != nil {
		return nil, err
	}

	b := &Blockchain{client: client}
	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()
	if err := b.refreshBlockCache(ctx); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Blockchain) StartCron() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		b.checkForConfirmations()
	}
}

func (b *Blockchain) checkForConfirmations() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	latest, err := b.getLatestBlock(ctx)
	if err != nil {
		log.Printf("failed to fetch latest block: %v", err)
		return
	}

	b.mu.RLock()
	unchanged := len(b.blockCache) > 0 && b.blockCache[0] == latest.Hash()
	b.mu.RUnlock()
	if unchanged {
		return
	}

	if err := b.refreshBlockCache(ctx); err != nil {
		log.Printf("failed to refresh block cache: %v", err)
	}
}

func (b *Blockchain) getLatestBlock(ctx context.Context) (*types.Header, error) {
	header, err := b.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, err
	}
	return header, nil
}

func (b *Blockchain) refreshBlockCache(ctx context.Context) error {
	latest, err := b.getLatestBlock(ctx)
	if err != nil {
		return err
	}

	cache := make([]common.Hash, 0, blockCacheSize)
	for i := latest.Number.Int64(); i >= 0 && len(cache) < blockCacheSize; i-- {
		header, err := b.client.HeaderByNumber(ctx, big.NewInt(i))
		if err != nil {
			return err
		}
		cache = append(cache, header.Hash())
	}
	b.mu.Lock()
	b.blockCache = cache
	b.mu.Unlock()
	return nil
}

type verifyRequest struct {
	OTP string `json:"otp"`
}

func (b *Blockchain) GetBlocks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	b.mu.RLock()
	cache := b.blockCache
	b.mu.RUnlock()
	json.NewEncoder(w).Encode(map[string]any{"blocks": cache})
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
	if req.OTP == "" {
		http.Error(w, "otp is required", http.StatusBadRequest)
		return
	}

	b.mu.RLock()
	valid := false
	for _, blockHash := range b.blockCache {
		if subtle.ConstantTimeCompare([]byte(req.OTP), []byte(HashToTOTP(blockHash, secretValue))) == 1 {
			valid = true
			break
		}
	}
	b.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"otp": req.OTP, "valid": valid})
}

type cacheResponse struct {
	Blocks    int     `json:"blocks"`
	ElapsedMs float64 `json:"elapsed_ms"`
}

// Cache forces a refresh of the in-memory block cache and reports how long the
// refresh took (server-side, excluding HTTP overhead). It backs the block
// caching benchmark but also lets operators trigger a refresh on demand.
func (b *Blockchain) Cache(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	start := time.Now()
	if err := b.refreshBlockCache(ctx); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	elapsed := time.Since(start)

	b.mu.RLock()
	n := len(b.blockCache)
	b.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(cacheResponse{
		Blocks:    n,
		ElapsedMs: float64(elapsed) / float64(time.Millisecond),
	})
}

func blockMAC(blockHash common.Hash, secret string) []byte {
	mac := hmac.New(sha512.New, []byte(secret))
	mac.Write(blockHash.Bytes())
	return mac.Sum(nil)
}

func HashBlock(blockHash common.Hash, secret string) string {
	return hex.EncodeToString(blockMAC(blockHash, secret))
}

func TOTPCode(mac []byte) string {
	offset := mac[len(mac)-1] & 0x0f
	binary := int(mac[offset]&0x7f)<<24 |
		int(mac[offset+1]&0xff)<<16 |
		int(mac[offset+2]&0xff)<<8 |
		int(mac[offset+3]&0xff)
	return fmt.Sprintf("%06d", binary%1_000_000)
}

func HashToTOTP(blockHash common.Hash, secret string) string {
	return TOTPCode(blockMAC(blockHash, secret))
}
