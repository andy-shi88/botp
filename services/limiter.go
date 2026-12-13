package services

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"
)

// AttemptLimiter bounds the number of verification attempts that reach the
// code comparison (q_v in Theorem 1). An attempt is reserved atomically before
// the comparison and refunded when the code is accepted, so the counter holds
// the non-accepted attempts (plus those in flight) of the current period. A
// key is locked once its counter reaches its limit, until its period ends.
//
// The period is a fixed window that starts with the first counted attempt of
// the key, so a key sees at most `limit` non-accepted attempts per period, also
// under concurrency: the reservation, not the outcome, is what is counted.
//
// Two keys are checked together: one per (account, client), which a single
// attacker exhausts without locking the account for everybody, and one per
// account, which bounds the total over all clients. The account limit is what
// bounds the forgery probability per period:
//
//	Pr[forgery per period] <= LimitAccount * w * (10^-d + 2^-31)
//
// The client limit is what keeps one client from locking out the legitimate
// user (see the denial-of-service discussion in the paper).
type AttemptLimiter interface {
	// Acquire reserves one attempt on every key. It reserves nothing and
	// returns ok=false with the remaining lock time if any key is at its limit.
	Acquire(ctx context.Context, keys []LimitKey) (ok bool, retryAfter time.Duration, err error)
	// Release refunds the reservation of an accepted attempt.
	Release(ctx context.Context, keys []LimitKey) error
	Name() string
}

// LimitKey is one counter: its name, its limit and its period.
type LimitKey struct {
	Key    string
	Limit  int
	Period time.Duration
}

// LimiterConfig is the attempt-limit part of the configuration.
type LimiterConfig struct {
	// LimitAccount is the maximum number of non-accepted attempts per account
	// and period, over all clients. 0 disables the account limit.
	LimitAccount int `json:"limit_account"`
	// LimitClient is the maximum per (account, client) and period. 0 disables it.
	LimitClient int `json:"limit_client"`
	// PeriodMs is the length of the window that starts with the first counted
	// attempt of a key; the key is locked for the rest of it once at its limit.
	PeriodMs int64 `json:"period_ms"`
}

func (c LimiterConfig) Enabled() bool {
	return c.PeriodMs > 0 && (c.LimitAccount > 0 || c.LimitClient > 0)
}

// Keys returns the counters that an attempt on (scheme, account, client) uses.
func (c LimiterConfig) Keys(scheme, account, client string) []LimitKey {
	if !c.Enabled() {
		return nil
	}
	p := time.Duration(c.PeriodMs) * time.Millisecond
	var ks []LimitKey
	if c.LimitAccount > 0 {
		ks = append(ks, LimitKey{Key: scheme + ":acct:" + account, Limit: c.LimitAccount, Period: p})
	}
	if c.LimitClient > 0 {
		ks = append(ks, LimitKey{Key: scheme + ":cli:" + account + "|" + client, Limit: c.LimitClient, Period: p})
	}
	return ks
}

func NewAttemptLimiter(backend, redisAddr string) (AttemptLimiter, error) {
	switch backend {
	case "", "memory":
		return NewMemoryLimiter(), nil
	case "redis":
		if redisAddr == "" {
			redisAddr = "127.0.0.1:6379"
		}
		p := newRedisPool(redisAddr, 64)
		if _, err := p.do("PING"); err != nil {
			return nil, fmt.Errorf("redis %s: %w", redisAddr, err)
		}
		return &RedisLimiter{pool: p}, nil
	default:
		return nil, fmt.Errorf("unknown STATE_BACKEND %q (memory|redis)", backend)
	}
}

// ---------------------------------------------------------------------------
// In-process limiter (single replica).

type memCounter struct {
	n     int
	until time.Time
}

type MemoryLimiter struct {
	mu  sync.Mutex
	now func() time.Time
	c   map[string]*memCounter
}

func NewMemoryLimiter() *MemoryLimiter {
	return &MemoryLimiter{now: time.Now, c: make(map[string]*memCounter)}
}

func (m *MemoryLimiter) Name() string { return "memory" }

func (m *MemoryLimiter) live(k string, now time.Time) *memCounter {
	c := m.c[k]
	if c != nil && !now.Before(c.until) {
		delete(m.c, k)
		c = nil
	}
	return c
}

func (m *MemoryLimiter) Acquire(_ context.Context, keys []LimitKey) (bool, time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var wait time.Duration
	for _, k := range keys {
		if c := m.live(k.Key, now); c != nil && c.n >= k.Limit {
			wait = max(wait, c.until.Sub(now))
		}
	}
	if wait > 0 {
		return false, wait, nil
	}
	for _, k := range keys {
		c := m.live(k.Key, now)
		if c == nil {
			c = &memCounter{until: now.Add(k.Period)}
			m.c[k.Key] = c
		}
		c.n++
	}
	// Bound the map: drop expired counters now and then.
	if len(m.c) > 100_000 {
		for k, c := range m.c {
			if !now.Before(c.until) {
				delete(m.c, k)
			}
		}
	}
	return true, 0, nil
}

func (m *MemoryLimiter) Release(_ context.Context, keys []LimitKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for _, k := range keys {
		if c := m.live(k.Key, now); c != nil && c.n > 0 {
			c.n--
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Redis limiter (shared by replicas). Both scripts touch all keys of one
// attempt atomically on the Redis side.

type RedisLimiter struct{ pool *redisPool }

func (r *RedisLimiter) Name() string { return "redis" }

func limiterKey(k string) string { return "wbotp:att:" + k }

// ARGV: limit_1, period_ms_1, limit_2, period_ms_2, ...
// Returns 0 if reserved, otherwise the largest remaining lock time in ms (>0).
const acquireScript = `local wait = 0
for i, k in ipairs(KEYS) do
  local lim = tonumber(ARGV[2*i-1])
  local cur = tonumber(redis.call('GET', k) or '0')
  if cur >= lim then
    local t = redis.call('PTTL', k)
    if t < 1 then t = 1 end
    if t > wait then wait = t end
  end
end
if wait > 0 then return wait end
for i, k in ipairs(KEYS) do
  if redis.call('INCR', k) == 1 then redis.call('PEXPIRE', k, ARGV[2*i]) end
end
return 0`

const releaseScript = `for _, k in ipairs(KEYS) do
  local cur = tonumber(redis.call('GET', k) or '0')
  if cur > 0 then redis.call('DECR', k) end
end
return 0`

func (r *RedisLimiter) Acquire(_ context.Context, keys []LimitKey) (bool, time.Duration, error) {
	if len(keys) == 0 {
		return true, 0, nil
	}
	args := []string{"EVAL", acquireScript, strconv.Itoa(len(keys))}
	for _, k := range keys {
		args = append(args, limiterKey(k.Key))
	}
	for _, k := range keys {
		args = append(args, strconv.Itoa(k.Limit), strconv.FormatInt(k.Period.Milliseconds(), 10))
	}
	v, err := r.pool.do(args...)
	if err != nil {
		return false, 0, err
	}
	n, ok := v.(int64)
	if !ok {
		return false, 0, fmt.Errorf("redis EVAL: unexpected %T", v)
	}
	if n > 0 {
		return false, time.Duration(n) * time.Millisecond, nil
	}
	return true, 0, nil
}

func (r *RedisLimiter) Release(_ context.Context, keys []LimitKey) error {
	if len(keys) == 0 {
		return nil
	}
	args := []string{"EVAL", releaseScript, strconv.Itoa(len(keys))}
	for _, k := range keys {
		args = append(args, limiterKey(k.Key))
	}
	_, err := r.pool.do(args...)
	return err
}
