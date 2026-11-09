package services

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"math/big"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

const (
	defaultRPCURL  = "https://ethereum-rpc.publicnode.com"
	rpcEnvVar      = "ETH_RPC_URL"
	startupTimeout = 10 * time.Second
	secretValue    = "supersecret"
)

// Reject reasons reported by /verify (and logged by the benchmarks).
const (
	ReasonNoMatch    = "no_match"
	ReasonReplay     = "replay"
	ReasonStaleCache = "stale_cache"
	ReasonError      = "error"
)

// Version is set from main (ldflags) and reported by /status.
var Version = "dev"

// BlockEntry is one cached block: its height and hash.
type BlockEntry struct {
	Height uint64      `json:"height"`
	Hash   common.Hash `json:"hash"`
}

// RuntimeConfig is the part of the configuration that experiments may change
// at runtime through /admin/config (only when ADMIN_API=1).
type RuntimeConfig struct {
	// Window is w, the number of most recent blocks accepted.
	Window int `json:"window"`
	// Frozen stops the background poller; POST /cache still refreshes.
	Frozen bool `json:"frozen"`
	// MaxCacheAgeMs rejects verification with stale_cache when the last
	// successful sync with the node is older than this. 0 disables the check.
	MaxCacheAgeMs int64 `json:"max_cache_age_ms"`
	// ReplayCheck enables the per-account consumed-state check.
	ReplayCheck bool `json:"replay_check"`
	// RefreshStepDelayMs sleeps between header fetches during a refresh. Only
	// used by the reorg experiment to force a refresh to straddle a reorg.
	RefreshStepDelayMs int64 `json:"refresh_step_delay_ms"`
}

type Config struct {
	RPCURL          string
	MasterSecret    string
	PollInterval    time.Duration
	RefreshAttempts int
	StateBackend    string
	RedisAddr       string
	AdminAPI        bool
	VerifyLog       bool
	Runtime         RuntimeConfig
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	switch strings.ToLower(os.Getenv(key)) {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// envDuration accepts Go durations ("36s") or plain seconds ("36").
func envDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return time.Duration(f * float64(time.Second))
	}
	log.Printf("invalid %s=%q, using %s", key, v, def)
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
		log.Printf("invalid %s=%q, using %d", key, v, def)
	}
	return def
}

// ConfigFromEnv reads the server configuration. Defaults: w=7, cache max age
// 36s, poll every 10s, replay check on, in-memory consumed state.
func ConfigFromEnv() Config {
	return Config{
		RPCURL:          envOr(rpcEnvVar, defaultRPCURL),
		MasterSecret:    envOr("MASTER_SECRET", secretValue),
		PollInterval:    envDuration("CACHE_POLL_INTERVAL", 10*time.Second),
		RefreshAttempts: envInt("REFRESH_ATTEMPTS", 3),
		StateBackend:    envOr("STATE_BACKEND", "memory"),
		RedisAddr:       os.Getenv("REDIS_ADDR"),
		AdminAPI:        envBool("ADMIN_API", false),
		VerifyLog:       envBool("VERIFY_LOG", false),
		Runtime: RuntimeConfig{
			Window:        envInt("WINDOW", 7),
			MaxCacheAgeMs: envDuration("CACHE_MAX_AGE", 36*time.Second).Milliseconds(),
			ReplayCheck:   envBool("REPLAY_CHECK", true),
		},
	}
}

type Blockchain struct {
	cfg    Config
	client *ethclient.Client
	store  ConsumedStore

	rtMu sync.RWMutex
	rt   RuntimeConfig

	// refreshMu serialises refreshes (poller and POST /cache).
	refreshMu sync.Mutex

	mu         sync.RWMutex
	blockCache []BlockEntry // newest first; replaced, never mutated in place
	lastSyncOK time.Time    // last successful refresh or unchanged-tip check
}

func dialRPC() (*ethclient.Client, error) {
	return ethclient.Dial(envOr(rpcEnvVar, defaultRPCURL))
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
	client, err := dialRPC()
	if err != nil {
		return common.Hash{}, err
	}
	defer client.Close()
	h, _, err := BlockHashFromLatestWithClient(client, number)
	return h, err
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

// NewBlockchain uses the configuration from the environment.
func NewBlockchain() (*Blockchain, error) { return NewBlockchainWithConfig(ConfigFromEnv()) }

func NewBlockchainWithConfig(cfg Config) (*Blockchain, error) {
	if cfg.Runtime.Window < 1 {
		cfg.Runtime.Window = 1
	}
	if cfg.RefreshAttempts < 1 {
		cfg.RefreshAttempts = 1
	}
	client, err := ethclient.Dial(cfg.RPCURL)
	if err != nil {
		return nil, err
	}
	store, err := NewConsumedStore(cfg.StateBackend, cfg.RedisAddr)
	if err != nil {
		return nil, err
	}

	b := &Blockchain{cfg: cfg, client: client, store: store, rt: cfg.Runtime}
	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()
	// A node that is not reachable yet must not keep the server down: the
	// poller keeps retrying and /verify answers stale_cache until it succeeds.
	if _, err := b.refreshBlockCache(ctx); err != nil {
		log.Printf("initial block cache refresh failed (will retry): %v", err)
	}
	log.Printf("config: window=%d max_cache_age=%dms poll=%s replay_check=%v backend=%s admin=%v",
		b.rt.Window, b.rt.MaxCacheAgeMs, cfg.PollInterval, b.rt.ReplayCheck, store.Name(), cfg.AdminAPI)
	return b, nil
}

func (b *Blockchain) runtimeConfig() RuntimeConfig {
	b.rtMu.RLock()
	defer b.rtMu.RUnlock()
	return b.rt
}

func (b *Blockchain) StartCron() {
	ticker := time.NewTicker(b.cfg.PollInterval)
	defer ticker.Stop()
	for range ticker.C {
		if b.runtimeConfig().Frozen {
			continue
		}
		b.checkForConfirmations()
	}
}

func (b *Blockchain) checkForConfirmations() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	latest, err := b.client.HeaderByNumber(ctx, nil)
	if err != nil {
		log.Printf("failed to fetch latest block: %v", err)
		return
	}

	window := b.runtimeConfig().Window
	b.mu.Lock()
	unchanged := len(b.blockCache) >= window && b.blockCache[0].Hash == latest.Hash()
	if unchanged {
		// The node answered and the tip has not moved: the cache is current.
		b.lastSyncOK = time.Now()
	}
	b.mu.Unlock()
	if unchanged {
		return
	}

	if _, err := b.refreshBlockCache(ctx); err != nil {
		log.Printf("failed to refresh block cache: %v", err)
	}
}

// RefreshResult describes one cache refresh.
type RefreshResult struct {
	Tip uint64
	// Attempts is the number of full fetches; >1 means a parent-hash mismatch
	// forced a retry.
	Attempts int
	// ParentMismatches counts discarded fetches whose blocks did not chain.
	ParentMismatches int
	Blocks           int
}

var errParentMismatch = errors.New("block cache refresh: parent-hash mismatch on every attempt")

// refreshBlockCache fetches the latest w blocks and replaces the cache. Each
// block's ParentHash must equal the hash of the block fetched after it (one
// height lower); otherwise the chain changed during the refresh (a reorg) and
// the fetch is discarded and retried. The old cache is kept on failure.
func (b *Blockchain) refreshBlockCache(ctx context.Context) (RefreshResult, error) {
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()

	rt := b.runtimeConfig()
	res := RefreshResult{}
	for attempt := 1; attempt <= b.cfg.RefreshAttempts; attempt++ {
		res.Attempts = attempt
		entries, ok, err := b.fetchChain(ctx, rt.Window, time.Duration(rt.RefreshStepDelayMs)*time.Millisecond)
		if err != nil {
			return res, err
		}
		if !ok {
			res.ParentMismatches++
			log.Printf("block cache refresh: parent-hash mismatch (attempt %d/%d), retrying",
				attempt, b.cfg.RefreshAttempts)
			continue
		}
		b.mu.Lock()
		b.blockCache = entries
		b.lastSyncOK = time.Now()
		b.mu.Unlock()
		res.Tip = entries[0].Height
		res.Blocks = len(entries)
		return res, nil
	}
	return res, errParentMismatch
}

// fetchChain fetches the tip and the window-1 blocks below it, top-down. It
// returns ok=false when a block's ParentHash does not match the next block.
func (b *Blockchain) fetchChain(ctx context.Context, window int, stepDelay time.Duration) ([]BlockEntry, bool, error) {
	latest, err := b.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	entries := make([]BlockEntry, 0, window)
	entries = append(entries, BlockEntry{Height: latest.Number.Uint64(), Hash: latest.Hash()})
	prev := latest
	for n := latest.Number.Int64() - 1; n >= 0 && len(entries) < window; n-- {
		if stepDelay > 0 {
			select {
			case <-time.After(stepDelay):
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		h, err := b.client.HeaderByNumber(ctx, big.NewInt(n))
		if err != nil {
			return nil, false, err
		}
		if prev.ParentHash != h.Hash() {
			return nil, false, nil
		}
		entries = append(entries, BlockEntry{Height: h.Number.Uint64(), Hash: h.Hash()})
		prev = h
	}
	return entries, true, nil
}

func (b *Blockchain) snapshot() ([]BlockEntry, time.Time) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.blockCache, b.lastSyncOK
}

// ---------------------------------------------------------------------------
// HTTP handlers

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type verifyRequest struct {
	Account string `json:"account"`
	OTP     string `json:"otp"`
}

type VerifyResponse struct {
	OTP     string `json:"otp"`
	Account string `json:"account"`
	Valid   bool   `json:"valid"`
	// Reason is empty when valid, otherwise no_match, replay, stale_cache or error.
	Reason string `json:"reason,omitempty"`
	// Height is the block the code was accepted for.
	Height uint64 `json:"height,omitempty"`
	// Tip is the newest cached block at verification time (tip_server).
	Tip        uint64  `json:"tip"`
	Window     int     `json:"window"`
	CacheAgeMs float64 `json:"cache_age_ms"`
	// HandlerMs is the time spent inside the handler, from entry until the
	// response is about to be written; it excludes network and HTTP overhead.
	HandlerMs float64 `json:"handler_ms"`
}

func (b *Blockchain) Verify(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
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

	resp := b.verify(r.Context(), req.Account, req.OTP, start)
	resp.HandlerMs = float64(time.Since(start)) / float64(time.Millisecond)
	if b.cfg.VerifyLog {
		line, _ := json.Marshal(resp)
		log.Printf("verify %s", line)
	}
	w.Header().Set("Server-Timing", "verify;dur="+strconv.FormatFloat(resp.HandlerMs, 'f', 3, 64))
	writeJSON(w, http.StatusOK, resp)
}

func (b *Blockchain) verify(ctx context.Context, account, otp string, now time.Time) VerifyResponse {
	rt := b.runtimeConfig()
	cache, lastOK := b.snapshot()
	if len(cache) > rt.Window {
		cache = cache[:rt.Window]
	}

	resp := VerifyResponse{OTP: otp, Account: account, Window: rt.Window}
	if len(cache) > 0 {
		resp.Tip = cache[0].Height
	}
	if !lastOK.IsZero() {
		resp.CacheAgeMs = float64(now.Sub(lastOK)) / float64(time.Millisecond)
	}
	if len(cache) == 0 || (rt.MaxCacheAgeMs > 0 && now.Sub(lastOK) > time.Duration(rt.MaxCacheAgeMs)*time.Millisecond) {
		resp.Reason = ReasonStaleCache
		return resp
	}

	var last uint64
	if rt.ReplayCheck {
		var err error
		if last, err = b.store.Last(ctx, account); err != nil {
			log.Printf("consumed-state read failed: %v", err)
			resp.Reason = ReasonError
			return resp
		}
	}

	secret := DeriveSecret(b.cfg.MasterSecret, account)
	var match uint64
	found, replayHit := false, false
	// Every candidate is checked (no early exit) so the time does not depend on
	// which block matched.
	for _, e := range cache {
		if subtle.ConstantTimeCompare([]byte(otp), []byte(HashToTOTP(e.Hash, secret))) != 1 {
			continue
		}
		if rt.ReplayCheck && e.Height <= last {
			replayHit = true
			continue
		}
		// On a code collision between two candidates, consume the lower one.
		if !found || e.Height < match {
			match, found = e.Height, true
		}
	}

	switch {
	case found && !rt.ReplayCheck:
		resp.Valid, resp.Height = true, match
	case found:
		ok, err := b.store.CompareAndSet(ctx, account, last, match)
		switch {
		case err != nil:
			log.Printf("consumed-state CAS failed: %v", err)
			resp.Reason = ReasonError
		case !ok:
			// Another request for this account won the race.
			resp.Reason = ReasonReplay
		default:
			resp.Valid, resp.Height = true, match
		}
	case replayHit:
		resp.Reason = ReasonReplay
	default:
		resp.Reason = ReasonNoMatch
	}
	return resp
}

type blocksResponse struct {
	Tip        uint64       `json:"tip"`
	Window     int          `json:"window"`
	Frozen     bool         `json:"frozen"`
	CacheAgeMs float64      `json:"cache_age_ms"`
	LastSyncOK string       `json:"last_sync_ok,omitempty"`
	Blocks     []BlockEntry `json:"blocks"`
}

func (b *Blockchain) GetBlocks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rt := b.runtimeConfig()
	cache, lastOK := b.snapshot()
	resp := blocksResponse{Window: rt.Window, Frozen: rt.Frozen, Blocks: cache}
	if resp.Blocks == nil {
		resp.Blocks = []BlockEntry{}
	}
	if len(cache) > 0 {
		resp.Tip = cache[0].Height
	}
	if !lastOK.IsZero() {
		resp.CacheAgeMs = float64(time.Since(lastOK)) / float64(time.Millisecond)
		resp.LastSyncOK = lastOK.UTC().Format(time.RFC3339Nano)
	}
	writeJSON(w, http.StatusOK, resp)
}

type cacheResponse struct {
	Blocks           int     `json:"blocks"`
	Tip              uint64  `json:"tip"`
	ElapsedMs        float64 `json:"elapsed_ms"`
	Attempts         int     `json:"attempts"`
	ParentMismatches int     `json:"parent_mismatches"`
	Error            string  `json:"error,omitempty"`
}

// Cache forces a refresh of the in-memory block cache and reports how long the
// refresh took (server-side, excluding HTTP overhead). It works while the
// poller is frozen.
func (b *Blockchain) Cache(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	start := time.Now()
	res, err := b.refreshBlockCache(ctx)
	out := cacheResponse{
		Blocks:           res.Blocks,
		Tip:              res.Tip,
		ElapsedMs:        float64(time.Since(start)) / float64(time.Millisecond),
		Attempts:         res.Attempts,
		ParentMismatches: res.ParentMismatches,
	}
	if err != nil {
		out.Error = err.Error()
		writeJSON(w, http.StatusBadGateway, out)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type statusResponse struct {
	Version         string        `json:"version"`
	GoVersion       string        `json:"go_version"`
	RPCURL          string        `json:"rpc_url"`
	StateBackend    string        `json:"state_backend"`
	PollIntervalMs  int64         `json:"poll_interval_ms"`
	RefreshAttempts int           `json:"refresh_attempts"`
	AdminAPI        bool          `json:"admin_api"`
	Runtime         RuntimeConfig `json:"runtime"`
	Tip             uint64        `json:"tip"`
	CacheAgeMs      float64       `json:"cache_age_ms"`
}

// Status reports the configuration the experiments record in env.md.
func (b *Blockchain) Status(w http.ResponseWriter, r *http.Request) {
	cache, lastOK := b.snapshot()
	s := statusResponse{
		Version:         Version,
		GoVersion:       runtime.Version(),
		RPCURL:          b.cfg.RPCURL,
		StateBackend:    b.store.Name(),
		PollIntervalMs:  b.cfg.PollInterval.Milliseconds(),
		RefreshAttempts: b.cfg.RefreshAttempts,
		AdminAPI:        b.cfg.AdminAPI,
		Runtime:         b.runtimeConfig(),
	}
	if len(cache) > 0 {
		s.Tip = cache[0].Height
	}
	if !lastOK.IsZero() {
		s.CacheAgeMs = float64(time.Since(lastOK)) / float64(time.Millisecond)
	}
	writeJSON(w, http.StatusOK, s)
}

type adminConfigRequest struct {
	Window             *int   `json:"window"`
	Frozen             *bool  `json:"frozen"`
	MaxCacheAgeMs      *int64 `json:"max_cache_age_ms"`
	ReplayCheck        *bool  `json:"replay_check"`
	RefreshStepDelayMs *int64 `json:"refresh_step_delay_ms"`
}

// AdminConfig reads (GET) or patches (POST) the runtime configuration. It is
// only registered when ADMIN_API=1 and exists for the experiments.
func (b *Blockchain) AdminConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		var req adminConfigRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		b.rtMu.Lock()
		if req.Window != nil && *req.Window >= 1 {
			b.rt.Window = *req.Window
		}
		if req.Frozen != nil {
			b.rt.Frozen = *req.Frozen
		}
		if req.MaxCacheAgeMs != nil {
			b.rt.MaxCacheAgeMs = *req.MaxCacheAgeMs
		}
		if req.ReplayCheck != nil {
			b.rt.ReplayCheck = *req.ReplayCheck
		}
		if req.RefreshStepDelayMs != nil {
			b.rt.RefreshStepDelayMs = *req.RefreshStepDelayMs
		}
		rt := b.rt
		b.rtMu.Unlock()
		log.Printf("admin: runtime config now %+v", rt)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, b.runtimeConfig())
}
