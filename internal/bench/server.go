package bench

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// NewHTTPClient returns a client tuned for many concurrent requests to one
// host. https URLs are accepted with self-signed certificates (R8 TLS).
func NewHTTPClient(timeout time.Duration, maxConns int) *http.Client {
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        maxConns,
		MaxIdleConnsPerHost: maxConns,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // testbed self-signed cert
		ForceAttemptHTTP2:   false,
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// Server is a client for the WB-OTP auth server.
type Server struct {
	Base string // e.g. http://wbotp-server:8080
	HTTP *http.Client
	// Token is sent as a bearer token to /admin/config (ADMIN_TOKEN on the
	// server; required for a server reachable from outside the testbed).
	Token string
}

func NewServer(base string, client *http.Client) *Server {
	if client == nil {
		client = NewHTTPClient(30*time.Second, 256)
	}
	return &Server{Base: strings.TrimRight(base, "/"), HTTP: client, Token: os.Getenv("ADMIN_TOKEN")}
}

type BlockEntry struct {
	Height uint64      `json:"height"`
	Hash   common.Hash `json:"hash"`
	Time   uint64      `json:"time"`
}

type Blocks struct {
	Tip        uint64       `json:"tip"`
	Window     int          `json:"window"`
	Frozen     bool         `json:"frozen"`
	CacheAgeMs float64      `json:"cache_age_ms"`
	TipAgeMs   float64      `json:"tip_age_ms"`
	Floor      uint64       `json:"floor"`
	Blocks     []BlockEntry `json:"blocks"`
}

type VerifyResult struct {
	Scheme       string  `json:"scheme"`
	Offset       int64   `json:"offset"`
	RetryAfterMs int64   `json:"retry_after_ms"`
	CASRetries   int     `json:"cas_retries"`
	Valid        bool    `json:"valid"`
	Reason       string  `json:"reason"`
	Height       uint64  `json:"height"`
	Tip          uint64  `json:"tip"`
	Window       int     `json:"window"`
	CacheAgeMs   float64 `json:"cache_age_ms"`
	TipAgeMs     float64 `json:"tip_age_ms"`
	BlockAgeMs   float64 `json:"block_age_ms"`
	Floor        uint64  `json:"floor"`
	HandlerMs    float64 `json:"handler_ms"`

	// Client-side fields.
	RoundTripMs float64 `json:"-"`
	HTTPStatus  int     `json:"-"`
	Sent        time.Time
}

// Outcome maps the result to accept/reject.
func (v VerifyResult) Outcome() string {
	if v.Valid {
		return Accept
	}
	return Reject
}

type CacheResult struct {
	Blocks           int     `json:"blocks"`
	Tip              uint64  `json:"tip"`
	ElapsedMs        float64 `json:"elapsed_ms"`
	Attempts         int     `json:"attempts"`
	ParentMismatches int     `json:"parent_mismatches"`
	Error            string  `json:"error"`
	RoundTripMs      float64 `json:"-"`
}

type RuntimeConfig struct {
	Window             *int   `json:"window,omitempty"`
	Frozen             *bool  `json:"frozen,omitempty"`
	MaxCacheAgeMs      *int64 `json:"max_cache_age_ms,omitempty"`
	ReplayCheck        *bool  `json:"replay_check,omitempty"`
	RefreshStepDelayMs *int64 `json:"refresh_step_delay_ms,omitempty"`
	MaxBlockAgeMs      *int64 `json:"max_block_age_ms,omitempty"`
	MaxClockSkewMs     *int64 `json:"max_clock_skew_ms,omitempty"`
	StartupFloor       *bool  `json:"startup_floor,omitempty"`
	ClockOffsetMs      *int64 `json:"clock_offset_ms,omitempty"`
	Limiter            *Limit `json:"limiter,omitempty"`
	TOTPStepMs         *int64 `json:"totp_step_ms,omitempty"`
	TOTPWindow         *int   `json:"totp_window,omitempty"`
	HOTPLookahead      *int   `json:"hotp_lookahead,omitempty"`
}

// Limit is the server's attempt-limit configuration (services.LimiterConfig).
// The zero value disables the limiter.
type Limit struct {
	LimitAccount int   `json:"limit_account"`
	LimitClient  int   `json:"limit_client"`
	PeriodMs     int64 `json:"period_ms"`
}

// Verify paths per scheme (R13 baselines are served by the same server).
var verifyPath = map[string]string{"wbotp": "/verify", "totp": "/verify/totp", "hotp": "/verify/hotp"}

func IntP(v int) *int       { return &v }
func Int64P(v int64) *int64 { return &v }
func BoolP(v bool) *bool    { return &v }

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Ms returns the milliseconds elapsed since t.
func Since(t time.Time) float64 { return ms(time.Since(t)) }

func (s *Server) doJSON(ctx context.Context, method, path string, in, out any) (int, error) {
	return s.doJSONH(ctx, method, path, nil, in, out)
}

func (s *Server) doJSONH(ctx context.Context, method, path string, hdr map[string]string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Base+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.Token != "" && strings.HasPrefix(path, "/admin/") {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
		}
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return resp.StatusCode, nil
}

// Verify posts a WB-OTP code and measures the client round trip.
func (s *Server) Verify(ctx context.Context, account, otp string) (VerifyResult, error) {
	return s.VerifyAs(ctx, "wbotp", account, otp, "")
}

// VerifyAs posts a code for scheme (wbotp, totp, hotp). A non-empty client is
// sent as X-Client-ID, the client identity of the attempt limiter when the
// server trusts that header (TRUST_CLIENT_HEADER=1, testbed only).
func (s *Server) VerifyAs(ctx context.Context, scheme, account, otp, client string) (VerifyResult, error) {
	path, ok := verifyPath[scheme]
	if !ok {
		return VerifyResult{}, fmt.Errorf("unknown scheme %q", scheme)
	}
	var hdr map[string]string
	if client != "" {
		hdr = map[string]string{"X-Client-ID": client}
	}
	var res VerifyResult
	res.Sent = time.Now()
	status, err := s.doJSONH(ctx, http.MethodPost, path, hdr, map[string]string{"account": account, "otp": otp}, &res)
	res.RoundTripMs = Since(res.Sent)
	res.HTTPStatus = status
	return res, err
}

// Ready reports whether GET /ready answers 200.
func (s *Server) Ready(ctx context.Context) (bool, error) {
	var out map[string]any
	status, err := s.doJSON(ctx, http.MethodGet, "/ready", nil, &out)
	if status == http.StatusServiceUnavailable {
		return false, nil
	}
	return err == nil && status == http.StatusOK, err
}

func (s *Server) Blocks(ctx context.Context) (Blocks, error) {
	var b Blocks
	_, err := s.doJSON(ctx, http.MethodGet, "/blocks", nil, &b)
	return b, err
}

// Refresh forces POST /cache.
func (s *Server) Refresh(ctx context.Context) (CacheResult, error) {
	var c CacheResult
	start := time.Now()
	_, err := s.doJSON(ctx, http.MethodPost, "/cache", nil, &c)
	c.RoundTripMs = Since(start)
	return c, err
}

func (s *Server) SetConfig(ctx context.Context, cfg RuntimeConfig) (map[string]any, error) {
	var out map[string]any
	_, err := s.doJSON(ctx, http.MethodPost, "/admin/config", cfg, &out)
	return out, err
}

func (s *Server) Status(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	_, err := s.doJSON(ctx, http.MethodGet, "/status", nil, &out)
	return out, err
}

// WaitReady polls /blocks until the cache holds at least min blocks.
func (s *Server) WaitReady(ctx context.Context, min int, timeout time.Duration) (Blocks, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		b, err := s.Blocks(ctx)
		if err == nil && len(b.Blocks) >= min {
			return b, nil
		}
		lastErr = err
		time.Sleep(500 * time.Millisecond)
	}
	return Blocks{}, fmt.Errorf("server %s not ready after %s (want %d cached blocks): %v", s.Base, timeout, min, lastErr)
}

// WaitPastFloor waits until codes signed c blocks behind the tip lie above the
// server's startup floor (tip >= floor + c + 1), so a run that starts right
// after the server does not measure the floor's start-up cost.
func (s *Server) WaitPastFloor(ctx context.Context, c uint64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b, err := s.Blocks(ctx)
		if err == nil && len(b.Blocks) > 0 && b.Tip >= b.Floor+c+1 {
			return nil
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return fmt.Errorf("server %s: tip did not pass the startup floor + %d within %s", s.Base, c, timeout)
}
