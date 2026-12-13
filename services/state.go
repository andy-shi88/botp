package services

import (
	"context"
	"fmt"
	"strconv"
	"sync"
)

// ConsumedStore keeps, per account, the height of the last block whose code was
// accepted. A code is only accepted for a block strictly above that height, and
// the height is advanced with an atomic compare-and-set so two concurrent
// requests carrying the same code cannot both succeed.
type ConsumedStore interface {
	Last(ctx context.Context, account string) (uint64, error)
	// CompareAndSet sets account's height to new only if it currently equals
	// old (a missing account counts as 0). It reports whether the swap happened.
	CompareAndSet(ctx context.Context, account string, old, new uint64) (bool, error)
	Name() string
}

func NewConsumedStore(backend, redisAddr string) (ConsumedStore, error) {
	switch backend {
	case "", "memory":
		return NewMemoryStore(), nil
	case "redis":
		if redisAddr == "" {
			redisAddr = "127.0.0.1:6379"
		}
		return NewRedisStore(redisAddr, 64)
	default:
		return nil, fmt.Errorf("unknown STATE_BACKEND %q (memory|redis)", backend)
	}
}

// MemoryStore is an in-process store. It is lost on restart and not shared
// between server replicas, which is acceptable for the single-instance testbed.
type MemoryStore struct {
	mu   sync.Mutex
	last map[string]uint64
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{last: make(map[string]uint64)} }

func (m *MemoryStore) Name() string { return "memory" }

func (m *MemoryStore) Last(_ context.Context, account string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last[account], nil
}

func (m *MemoryStore) CompareAndSet(_ context.Context, account string, old, new uint64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last[account] != old {
		return false, nil
	}
	m.last[account] = new
	return true, nil
}

// RedisStore keeps the consumed state in Redis; the compare-and-set runs as a
// Lua script, so it is atomic on the Redis side. With appendonly yes and
// appendfsync always (the testbed default), Redis writes and fsyncs the AOF
// before it answers, so an accept is only returned after the new height is on
// disk. Replicas of the auth server share one Redis primary; asynchronous Redis
// replication or failover could lose an acknowledged write and is not assumed.
type RedisStore struct {
	pool *redisPool
}

const casScript = `local cur = redis.call('GET', KEYS[1]) or '0'
if cur == ARGV[1] then redis.call('SET', KEYS[1], ARGV[2]) return 1 end
return 0`

func NewRedisStore(addr string, size int) (*RedisStore, error) {
	p := newRedisPool(addr, size)
	if _, err := p.do("PING"); err != nil {
		return nil, fmt.Errorf("redis %s: %w", addr, err)
	}
	return &RedisStore{pool: p}, nil
}

func (r *RedisStore) Name() string { return "redis" }

func redisKey(account string) string { return "wbotp:last:" + account }

func (r *RedisStore) Last(_ context.Context, account string) (uint64, error) {
	v, err := r.pool.do("GET", redisKey(account))
	if err != nil {
		return 0, err
	}
	if v == nil {
		return 0, nil
	}
	s, ok := v.(string)
	if !ok {
		return 0, fmt.Errorf("redis GET: unexpected %T", v)
	}
	return strconv.ParseUint(s, 10, 64)
}

func (r *RedisStore) CompareAndSet(_ context.Context, account string, old, new uint64) (bool, error) {
	v, err := r.pool.do("EVAL", casScript, "1", redisKey(account),
		strconv.FormatUint(old, 10), strconv.FormatUint(new, 10))
	if err != nil {
		return false, err
	}
	n, ok := v.(int64)
	if !ok {
		return false, fmt.Errorf("redis EVAL: unexpected %T", v)
	}
	return n == 1, nil
}

// Set overwrites the stored height. Only used by the lifecycle experiment (R11)
// to emulate restoring an older backup of the store.
func (r *RedisStore) Set(_ context.Context, account string, v uint64) error {
	_, err := r.pool.do("SET", redisKey(account), strconv.FormatUint(v, 10))
	return err
}
