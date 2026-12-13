package services

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	// ReasonStaleChain: the newest cached block is older than MaxBlockAge, so the
	// chain view has stopped advancing (stalled chain or a frozen but responsive
	// feed). No entry of the window can be accepted.
	ReasonStaleChain = "stale_chain"
	// ReasonClockSkew: the newest cached block carries a timestamp further in the
	// future than MaxClockSkew, i.e. the server clock is behind the chain.
	ReasonClockSkew = "clock_skew"
	// ReasonExpired: the code matches a cached block older than MaxBlockAge.
	ReasonExpired = "expired"
	// ReasonBelowFloor: the code matches a block at or below the startup floor,
	// the tip seen at the first refresh after the server started.
	ReasonBelowFloor = "below_floor"
	// ReasonLocked: the attempt limit of the account or of the (account,
	// client) pair is reached; the code is not compared at all.
	ReasonLocked = "locked"
)

// maxCASRetries bounds the retries of a compare-and-set that lost against a
// concurrent accept of a lower height (Algorithm 3).
const maxCASRetries = 8

// Version is set from main (ldflags) and reported by /status.
var Version = "dev"

// BlockEntry is one cached block: its height, hash and header timestamp (Unix
// seconds). The light node verifies the header, so the timestamp is part of the
// validated data; the hash commits to both the height and the timestamp.
type BlockEntry struct {
	Height uint64      `json:"height"`
	Hash   common.Hash `json:"hash"`
	Time   uint64      `json:"time"`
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
	// MaxBlockAgeMs (L_max) bounds the age of the block a code is anchored to:
	// an entry whose header timestamp is older than this is not a candidate.
	// This bounds the lifetime of every accepted code even when the chain view
	// stops advancing while refreshes keep succeeding. 0 disables the check.
	MaxBlockAgeMs int64 `json:"max_block_age_ms"`
	// MaxClockSkewMs fails closed when the newest block's timestamp is more than
	// this far ahead of the server clock (server clock behind the chain).
	// 0 disables the check (anvil mines bursts with synthetic timestamps).
	MaxClockSkewMs int64 `json:"max_clock_skew_ms"`
	// StartupFloor rejects every entry at or below the tip of the first
	// successful refresh after the server started, so no code that could have
	// been accepted before a crash or restart is accepted again, whatever the
	// consumed-state store remembers.
	StartupFloor bool `json:"startup_floor"`
	// ClockOffsetMs shifts the server clock used by /verify. Test hook for the
	// clock experiments (R10); only settable through the admin API.
	ClockOffsetMs int64 `json:"clock_offset_ms"`
	// Limiter bounds the verification attempts per account and per (account,
	// client) pair (q_v in Theorem 1); see AttemptLimiter.
	Limiter LimiterConfig `json:"limiter"`
	// Baselines (R13): TOTP step and +-window, HOTP look-ahead.
	TOTPStepMs    int64 `json:"totp_step_ms"`
	TOTPWindow    int   `json:"totp_window"`
	HOTPLookahead int   `json:"hotp_lookahead"`
}

type Config struct {
	RPCURL          string
	MasterSecret    string
	PollInterval    time.Duration
	RefreshAttempts int
	// RefreshTimeout bounds one refresh (all attempts): rho <= RefreshTimeout.
	RefreshTimeout time.Duration
	StateBackend   string
	RedisAddr      string
	AdminAPI       bool
	// AdminToken, if set, must be sent as "Authorization: Bearer <token>" to
	// /admin/config. Required whenever the server is reachable from outside the
	// testbed network (remote deployment, R4 at a second site).
	AdminToken string
	VerifyLog  bool
	// TrustClientHeader takes the client identity for the attempt limiter from
	// the X-Client-ID header instead of the TCP peer address. Testbed only: all
	// benchmark traffic comes from one container, so the experiments name the
	// simulated clients themselves.
	TrustClientHeader bool
	// ReadyOffset is c for /ready: a replica reports ready only once its tip
	// exceeds the startup floor by c, i.e. once fresh codes can be accepted.
	ReadyOffset uint64
	Runtime     RuntimeConfig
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
		RPCURL:            envOr(rpcEnvVar, defaultRPCURL),
		MasterSecret:      envOr("MASTER_SECRET", secretValue),
		PollInterval:      envDuration("CACHE_POLL_INTERVAL", 10*time.Second),
		RefreshAttempts:   envInt("REFRESH_ATTEMPTS", 3),
		RefreshTimeout:    envDuration("REFRESH_TIMEOUT", 8*time.Second),
		StateBackend:      envOr("STATE_BACKEND", "memory"),
		RedisAddr:         os.Getenv("REDIS_ADDR"),
		AdminAPI:          envBool("ADMIN_API", false),
		AdminToken:        os.Getenv("ADMIN_TOKEN"),
		VerifyLog:         envBool("VERIFY_LOG", false),
		TrustClientHeader: envBool("TRUST_CLIENT_HEADER", false),
		ReadyOffset:       uint64(max(envInt("READY_OFFSET", 3), 0)),
		Runtime: RuntimeConfig{
			// At most 10 non-accepted attempts per account and 15 min, i.e. a
			// forgery probability of at most 10*w*(1e-6+2^-31) ~ 7e-5 per
			// period for w=7, d=6; and 5 per (account, client), so a single
			// client cannot lock the account by itself. 0 disables a limit.
			Limiter: LimiterConfig{
				LimitAccount: envInt("ATTEMPT_LIMIT_ACCOUNT", 10),
				LimitClient:  envInt("ATTEMPT_LIMIT_CLIENT", 5),
				PeriodMs:     envDuration("ATTEMPT_PERIOD", 15*time.Minute).Milliseconds(),
			},
			TOTPStepMs:    envDuration("TOTP_STEP", 30*time.Second).Milliseconds(),
			TOTPWindow:    envInt("TOTP_WINDOW", 1),
			HOTPLookahead: envInt("HOTP_LOOKAHEAD", 10),
			Window:        envInt("WINDOW", 7),
			MaxCacheAgeMs: envDuration("CACHE_MAX_AGE", 36*time.Second).Milliseconds(),
			ReplayCheck:   envBool("REPLAY_CHECK", true),
			// 120 s = (w+3) block intervals: above the natural age of any
			// entry of a w=7 window (about 84 s plus the server's lag), so it
			// only binds when the view stops advancing.
			MaxBlockAgeMs:  envDuration("MAX_BLOCK_AGE", 120*time.Second).Milliseconds(),
			MaxClockSkewMs: envDuration("MAX_CLOCK_SKEW", 15*time.Second).Milliseconds(),
			StartupFloor:   envBool("STARTUP_FLOOR", true),
		},
	}
}

type Blockchain struct {
	cfg     Config
	client  *ethclient.Client
	store   ConsumedStore
	limiter AttemptLimiter

	rtMu sync.RWMutex
	rt   RuntimeConfig

	// refreshMu serialises refreshes (poller and POST /cache).
	refreshMu sync.Mutex

	mu         sync.RWMutex
	blockCache []BlockEntry // newest first; replaced, never mutated in place
	lastSyncOK time.Time    // last successful refresh or unchanged-tip check

	// floor is the tip of the first successful refresh after start; see
	// RuntimeConfig.StartupFloor. floorSet guards it (height 0 is a valid tip).
	floor    atomic.Uint64
	floorSet atomic.Bool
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
	if cfg.RefreshTimeout <= 0 {
		cfg.RefreshTimeout = 8 * time.Second
	}
	client, err := ethclient.Dial(cfg.RPCURL)
	if err != nil {
		return nil, err
	}
	store, err := NewConsumedStore(cfg.StateBackend, cfg.RedisAddr)
	if err != nil {
		return nil, err
	}

	// The attempt counters live in the same backend as the consumed state, so
	// replicas that share one Redis also share their limits.
	limiter, err := NewAttemptLimiter(cfg.StateBackend, cfg.RedisAddr)
	if err != nil {
		return nil, err
	}

	b := &Blockchain{cfg: cfg, client: client, store: store, limiter: limiter, rt: cfg.Runtime}
	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()
	// A node that is not reachable yet must not keep the server down: the
	// poller keeps retrying and /verify answers stale_cache until it succeeds.
	if _, err := b.refreshBlockCache(ctx); err != nil {
		log.Printf("initial block cache refresh failed (will retry): %v", err)
	}
	log.Printf("config: window=%d max_cache_age=%dms max_block_age=%dms max_clock_skew=%dms startup_floor=%v poll=%s refresh_timeout=%s replay_check=%v backend=%s admin=%v limiter=%+v ready_offset=%d",
		b.rt.Window, b.rt.MaxCacheAgeMs, b.rt.MaxBlockAgeMs, b.rt.MaxClockSkewMs, b.rt.StartupFloor,
		cfg.PollInterval, cfg.RefreshTimeout, b.rt.ReplayCheck, store.Name(), cfg.AdminAPI, b.rt.Limiter, cfg.ReadyOffset)
	if cfg.AdminAPI && cfg.AdminToken == "" {
		log.Printf("warning: admin API without ADMIN_TOKEN; never expose this server outside the testbed network")
	}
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
	ctx, cancel := context.WithTimeout(context.Background(), b.cfg.RefreshTimeout)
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
		// The first committed tip after start becomes the startup floor. It is
		// stored before the cache is published, so no verification can see a
		// non-empty cache without the floor.
		if !b.floorSet.Load() {
			b.floor.Store(entries[0].Height)
			b.floorSet.Store(true)
			log.Printf("startup floor set to height %d", entries[0].Height)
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
	entries = append(entries, BlockEntry{Height: latest.Number.Uint64(), Hash: latest.Hash(), Time: latest.Time})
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
		entries = append(entries, BlockEntry{Height: h.Number.Uint64(), Hash: h.Hash(), Time: h.Time})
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
	// Scheme is wbotp, totp or hotp (R13 baselines).
	Scheme  string `json:"scheme"`
	OTP     string `json:"otp"`
	Account string `json:"account"`
	Valid   bool   `json:"valid"`
	// Reason is empty when valid, otherwise one of the Reason* constants.
	Reason string `json:"reason,omitempty"`
	// Height is the block the code was accepted for (the time step for TOTP,
	// the counter for HOTP).
	Height uint64 `json:"height,omitempty"`
	// Tip is the newest cached block at verification time (tip_server); the
	// server's current step for TOTP, its next expected counter for HOTP.
	Tip uint64 `json:"tip"`
	// Offset is, for TOTP, the accepted step minus the server's step, and, for
	// HOTP, the accepted counter minus the expected one.
	Offset     int64   `json:"offset,omitempty"`
	Window     int     `json:"window"`
	CacheAgeMs float64 `json:"cache_age_ms"`
	// TipAgeMs is the age of the newest cached block (server clock minus its
	// header timestamp); BlockAgeMs the age of the block the code matched.
	TipAgeMs   float64 `json:"tip_age_ms"`
	BlockAgeMs float64 `json:"block_age_ms,omitempty"`
	// Floor is the startup floor in effect (0 when disabled or not yet set).
	Floor uint64 `json:"floor,omitempty"`
	// RetryAfterMs is the remaining lock time when Reason is locked.
	RetryAfterMs int64 `json:"retry_after_ms,omitempty"`
	// CASRetries counts compare-and-sets that lost against a concurrent accept
	// of a lower height and were retried.
	CASRetries int `json:"cas_retries,omitempty"`
	// HandlerMs is the time spent inside the handler, from entry until the
	// response is about to be written; it excludes network and HTTP overhead.
	HandlerMs float64 `json:"handler_ms"`
}

// clientID identifies the client for the per-(account, client) attempt limit:
// the TCP peer address, or X-Client-ID in the testbed (TrustClientHeader).
func (b *Blockchain) clientID(r *http.Request) string {
	if b.cfg.TrustClientHeader {
		if id := r.Header.Get("X-Client-ID"); id != "" {
			return id
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Verify handles POST /verify (WB-OTP). VerifyTOTP and VerifyHOTP serve the
// baselines on /verify/totp and /verify/hotp.
func (b *Blockchain) Verify(w http.ResponseWriter, r *http.Request) { b.handleVerify(w, r, b.verify) }
func (b *Blockchain) VerifyTOTP(w http.ResponseWriter, r *http.Request) {
	b.handleVerify(w, r, b.verifyTOTP)
}
func (b *Blockchain) VerifyHOTP(w http.ResponseWriter, r *http.Request) {
	b.handleVerify(w, r, b.verifyHOTP)
}

type verifyFunc func(ctx context.Context, account, client, otp string, start time.Time) VerifyResponse

func (b *Blockchain) handleVerify(w http.ResponseWriter, r *http.Request, fn verifyFunc) {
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

	resp := fn(r.Context(), req.Account, b.clientID(r), req.OTP, start)
	resp.HandlerMs = float64(time.Since(start)) / float64(time.Millisecond)
	if b.cfg.VerifyLog {
		line, _ := json.Marshal(resp)
		log.Printf("verify %s", line)
	}
	w.Header().Set("Server-Timing", "verify;dur="+strconv.FormatFloat(resp.HandlerMs, 'f', 3, 64))
	if resp.Reason == ReasonLocked {
		w.Header().Set("Retry-After", strconv.FormatInt((resp.RetryAfterMs+999)/1000, 10))
	}
	writeJSON(w, http.StatusOK, resp)
}

// blockAge is the age of a block at time now according to its header timestamp.
func blockAge(now time.Time, e BlockEntry) time.Duration {
	return now.Sub(time.Unix(int64(e.Time), 0))
}

// acquire reserves one attempt on the limiter keys. It fails closed: a limiter
// error rejects the attempt as error, a key at its limit as locked.
func (b *Blockchain) acquire(ctx context.Context, keys []LimitKey, resp *VerifyResponse) bool {
	if len(keys) == 0 {
		return true
	}
	ok, wait, err := b.limiter.Acquire(ctx, keys)
	switch {
	case err != nil:
		log.Printf("attempt limiter failed: %v", err)
		resp.Reason = ReasonError
		return false
	case !ok:
		resp.Reason = ReasonLocked
		resp.RetryAfterMs = max(wait.Milliseconds(), 1)
		return false
	}
	return true
}

// release refunds a reserved attempt: after an accept, and after a server-side
// error, which says nothing about the code and must not lock the user out.
func (b *Blockchain) release(ctx context.Context, keys []LimitKey) {
	if len(keys) == 0 {
		return
	}
	if err := b.limiter.Release(ctx, keys); err != nil {
		log.Printf("attempt limiter release failed: %v", err)
	}
}

// advance moves the consumed state of key from last to target with a
// compare-and-set. A CAS can lose against a concurrent accept of a lower
// height (or step, or counter); the target is then still valid, so the CAS is
// retried against the new value. It is a replay only once stillValid(current)
// is false, i.e. a concurrent request consumed the same or a later value.
func (b *Blockchain) advance(ctx context.Context, key string, last, target uint64, stillValid func(uint64) bool) (ok bool, reason string, retries int) {
	for i := 0; ; i++ {
		ok, err := b.store.CompareAndSet(ctx, key, last, target)
		if err != nil {
			log.Printf("consumed-state CAS failed: %v", err)
			return false, ReasonError, i
		}
		if ok {
			return true, "", i
		}
		if i >= maxCASRetries {
			return false, ReasonReplay, i
		}
		cur, err := b.store.Last(ctx, key)
		if err != nil {
			log.Printf("consumed-state read failed: %v", err)
			return false, ReasonError, i
		}
		if !stillValid(cur) {
			return false, ReasonReplay, i
		}
		last = cur
	}
}

func (b *Blockchain) verify(ctx context.Context, account, client, otp string, start time.Time) VerifyResponse {
	rt := b.runtimeConfig()
	cache, lastOK := b.snapshot()
	if len(cache) > rt.Window {
		cache = cache[:rt.Window]
	}
	// now is the server clock used for every age check; ClockOffsetMs is a test
	// hook that simulates a shifted server clock.
	now := start.Add(time.Duration(rt.ClockOffsetMs) * time.Millisecond)
	maxBlockAge := time.Duration(rt.MaxBlockAgeMs) * time.Millisecond

	resp := VerifyResponse{Scheme: SchemeWBOTP, OTP: otp, Account: account, Window: rt.Window}
	if len(cache) > 0 {
		resp.Tip = cache[0].Height
		resp.TipAgeMs = float64(blockAge(now, cache[0])) / float64(time.Millisecond)
	}
	if !lastOK.IsZero() {
		resp.CacheAgeMs = float64(start.Sub(lastOK)) / float64(time.Millisecond)
	}
	// Liveness of the light node: the last successful sync must be recent.
	if len(cache) == 0 || (rt.MaxCacheAgeMs > 0 && start.Sub(lastOK) > time.Duration(rt.MaxCacheAgeMs)*time.Millisecond) {
		resp.Reason = ReasonStaleCache
		return resp
	}
	// Freshness of the chain view, from validated header timestamps. A tip from
	// the future means the server clock is behind the chain; a tip older than
	// L_max means the view stopped advancing although refreshes succeed.
	tipAge := blockAge(now, cache[0])
	if rt.MaxClockSkewMs > 0 && -tipAge > time.Duration(rt.MaxClockSkewMs)*time.Millisecond {
		resp.Reason = ReasonClockSkew
		return resp
	}
	if maxBlockAge > 0 && tipAge > maxBlockAge {
		resp.Reason = ReasonStaleChain
		return resp
	}

	// Attempt limit (q_v): reserved before any code is compared, after the
	// view checks, so an outage of the light node does not burn attempts.
	keys := rt.Limiter.Keys(SchemeWBOTP, account, client)
	if !b.acquire(ctx, keys, &resp) {
		return resp
	}

	var last uint64
	if rt.ReplayCheck {
		var err error
		if last, err = b.store.Last(ctx, account); err != nil {
			log.Printf("consumed-state read failed: %v", err)
			resp.Reason = ReasonError
			b.release(ctx, keys)
			return resp
		}
	}
	var floor uint64
	if rt.StartupFloor {
		floor = b.floor.Load()
		resp.Floor = floor
	}

	secret := DeriveSecret(b.cfg.MasterSecret, account)
	var match BlockEntry
	found, replayHit, floorHit, expiredHit := false, false, false, false
	// Every candidate is checked (no early exit), so a digit match on a block
	// that is already consumed, below the floor or expired does not hide a
	// valid candidate, and the time does not depend on which block matched.
	for _, e := range cache {
		if subtle.ConstantTimeCompare([]byte(otp), []byte(HashToTOTP(e.Hash, secret))) != 1 {
			continue
		}
		switch {
		case rt.ReplayCheck && e.Height <= last:
			replayHit = true
			continue
		case e.Height <= floor:
			floorHit = true
			continue
		case maxBlockAge > 0 && blockAge(now, e) > maxBlockAge:
			expiredHit = true
			continue
		}
		// On a code collision between two candidates, consume the lower one.
		if !found || e.Height < match.Height {
			match, found = e, true
		}
	}

	accept := func() {
		resp.Valid, resp.Height = true, match.Height
		resp.BlockAgeMs = float64(blockAge(now, match)) / float64(time.Millisecond)
		b.release(ctx, keys)
	}
	switch {
	case found && !rt.ReplayCheck:
		accept()
	case found:
		// The new height is written before the accept is returned; with a
		// durable backend the write is persisted first (see ConsumedStore).
		ok, reason, retries := b.advance(ctx, account, last, match.Height,
			func(cur uint64) bool { return match.Height > cur })
		resp.CASRetries = retries
		if ok {
			accept()
		} else {
			resp.Reason = reason
			if reason == ReasonError {
				b.release(ctx, keys)
			}
		}
	case replayHit:
		resp.Reason = ReasonReplay
	case floorHit:
		resp.Reason = ReasonBelowFloor
	case expiredHit:
		resp.Reason = ReasonExpired
	default:
		resp.Reason = ReasonNoMatch
	}
	return resp
}

type readyResponse struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
	Tip    uint64 `json:"tip"`
	Floor  uint64 `json:"floor"`
	Offset uint64 `json:"offset"`
}

// Ready answers 200 only when the replica can accept fresh codes: its view is
// live and fresh and, with the startup floor, its tip exceeds the floor by c
// (READY_OFFSET). A load balancer that gates on it keeps a restarted replica
// out of rotation for the ~(c+1) blocks in which it would reject every code.
func (b *Blockchain) Ready(w http.ResponseWriter, r *http.Request) {
	rt := b.runtimeConfig()
	cache, lastOK := b.snapshot()
	now := time.Now().Add(time.Duration(rt.ClockOffsetMs) * time.Millisecond)
	out := readyResponse{Floor: b.floor.Load(), Offset: b.cfg.ReadyOffset}
	switch {
	case len(cache) == 0:
		out.Reason = "no_cache"
	case rt.MaxCacheAgeMs > 0 && time.Since(lastOK) > time.Duration(rt.MaxCacheAgeMs)*time.Millisecond:
		out.Reason = ReasonStaleCache
	case rt.MaxBlockAgeMs > 0 && blockAge(now, cache[0]) > time.Duration(rt.MaxBlockAgeMs)*time.Millisecond:
		out.Reason = ReasonStaleChain
	case rt.StartupFloor && (!b.floorSet.Load() || cache[0].Height < out.Floor+b.cfg.ReadyOffset+1):
		out.Reason = ReasonBelowFloor
	default:
		out.Ready = true
	}
	if len(cache) > 0 {
		out.Tip = cache[0].Height
	}
	status := http.StatusOK
	if !out.Ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, out)
}

type blocksResponse struct {
	Tip        uint64       `json:"tip"`
	Window     int          `json:"window"`
	Frozen     bool         `json:"frozen"`
	CacheAgeMs float64      `json:"cache_age_ms"`
	TipAgeMs   float64      `json:"tip_age_ms"`
	Floor      uint64       `json:"floor"`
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
	resp := blocksResponse{Window: rt.Window, Frozen: rt.Frozen, Blocks: cache, Floor: b.floor.Load()}
	if resp.Blocks == nil {
		resp.Blocks = []BlockEntry{}
	}
	if len(cache) > 0 {
		resp.Tip = cache[0].Height
		now := time.Now().Add(time.Duration(rt.ClockOffsetMs) * time.Millisecond)
		resp.TipAgeMs = float64(blockAge(now, cache[0])) / float64(time.Millisecond)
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
	Version          string        `json:"version"`
	GoVersion        string        `json:"go_version"`
	RPCURL           string        `json:"rpc_url"`
	StateBackend     string        `json:"state_backend"`
	Limiter          string        `json:"limiter_backend"`
	ReadyOffset      uint64        `json:"ready_offset"`
	TrustClientHdr   bool          `json:"trust_client_header"`
	PollIntervalMs   int64         `json:"poll_interval_ms"`
	RefreshAttempts  int           `json:"refresh_attempts"`
	RefreshTimeoutMs int64         `json:"refresh_timeout_ms"`
	Floor            uint64        `json:"floor"`
	AdminAPI         bool          `json:"admin_api"`
	Runtime          RuntimeConfig `json:"runtime"`
	Tip              uint64        `json:"tip"`
	CacheAgeMs       float64       `json:"cache_age_ms"`
}

// Status reports the configuration the experiments record in env.md.
func (b *Blockchain) Status(w http.ResponseWriter, r *http.Request) {
	cache, lastOK := b.snapshot()
	s := statusResponse{
		Version:          Version,
		GoVersion:        runtime.Version(),
		RPCURL:           b.cfg.RPCURL,
		StateBackend:     b.store.Name(),
		Limiter:          b.limiter.Name(),
		ReadyOffset:      b.cfg.ReadyOffset,
		TrustClientHdr:   b.cfg.TrustClientHeader,
		PollIntervalMs:   b.cfg.PollInterval.Milliseconds(),
		RefreshAttempts:  b.cfg.RefreshAttempts,
		RefreshTimeoutMs: b.cfg.RefreshTimeout.Milliseconds(),
		Floor:            b.floor.Load(),
		AdminAPI:         b.cfg.AdminAPI,
		Runtime:          b.runtimeConfig(),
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
	MaxBlockAgeMs      *int64 `json:"max_block_age_ms"`
	MaxClockSkewMs     *int64 `json:"max_clock_skew_ms"`
	StartupFloor       *bool  `json:"startup_floor"`
	ClockOffsetMs      *int64 `json:"clock_offset_ms"`
	// Limiter replaces the whole attempt-limit configuration.
	Limiter       *LimiterConfig `json:"limiter"`
	TOTPStepMs    *int64         `json:"totp_step_ms"`
	TOTPWindow    *int           `json:"totp_window"`
	HOTPLookahead *int           `json:"hotp_lookahead"`
}

// AdminConfig reads (GET) or patches (POST) the runtime configuration. It is
// only registered when ADMIN_API=1 and exists for the experiments.
func (b *Blockchain) AdminConfig(w http.ResponseWriter, r *http.Request) {
	if b.cfg.AdminToken != "" &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.cfg.AdminToken)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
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
		if req.MaxBlockAgeMs != nil {
			b.rt.MaxBlockAgeMs = *req.MaxBlockAgeMs
		}
		if req.MaxClockSkewMs != nil {
			b.rt.MaxClockSkewMs = *req.MaxClockSkewMs
		}
		if req.StartupFloor != nil {
			b.rt.StartupFloor = *req.StartupFloor
		}
		if req.ClockOffsetMs != nil {
			b.rt.ClockOffsetMs = *req.ClockOffsetMs
		}
		if req.Limiter != nil {
			b.rt.Limiter = *req.Limiter
		}
		if req.TOTPStepMs != nil && *req.TOTPStepMs > 0 {
			b.rt.TOTPStepMs = *req.TOTPStepMs
		}
		if req.TOTPWindow != nil && *req.TOTPWindow >= 0 {
			b.rt.TOTPWindow = *req.TOTPWindow
		}
		if req.HOTPLookahead != nil && *req.HOTPLookahead >= 1 {
			b.rt.HOTPLookahead = *req.HOTPLookahead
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
