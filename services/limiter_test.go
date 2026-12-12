package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func withLimiter(b *Blockchain, cfg LimiterConfig) *Blockchain {
	b.limiter = NewMemoryLimiter()
	b.rt.Limiter = cfg
	return b
}

// The account limit holds under concurrency: of many simultaneous wrong codes,
// exactly LimitAccount are compared and the rest are locked.
func TestLimiterBoundUnderConcurrency(t *testing.T) {
	b := withLimiter(newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true}),
		LimiterConfig{LimitAccount: 10, PeriodMs: 60_000})
	var compared, locked atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			r := b.verify(context.Background(), "mallory-target", "c"+string(rune('a'+i%26)), "000000", time.Now())
			switch r.Reason {
			case ReasonNoMatch:
				compared.Add(1)
			case ReasonLocked:
				locked.Add(1)
				if r.RetryAfterMs <= 0 {
					t.Errorf("locked without retry_after: %+v", r)
				}
			case "":
				// 000000 matched a block by chance; it still counts as compared.
				compared.Add(1)
			default:
				t.Errorf("unexpected reason %q", r.Reason)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if compared.Load() != 10 || locked.Load() != 190 {
		t.Fatalf("compared=%d locked=%d, want 10 and 190", compared.Load(), locked.Load())
	}
}

// Accepted logins are refunded, so a legitimate user who logs in often is
// never locked; only non-accepted attempts count.
func TestLimiterRefundsAccepts(t *testing.T) {
	b := withLimiter(newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true}),
		LimiterConfig{LimitAccount: 2, PeriodMs: 60_000})
	ctx := context.Background()
	// One wrong code, then six accepts on increasing heights, then one wrong.
	if r := b.verify(ctx, "alice", "c1", "000001", time.Now()); r.Valid {
		t.Fatal("wrong code accepted")
	}
	for i := 5; i >= 0; i-- {
		if r := b.verify(ctx, "alice", "c1", codeFor("alice", b.blockCache[i]), time.Now()); !r.Valid {
			t.Fatalf("login %d: %+v", i, r)
		}
	}
	if r := b.verify(ctx, "alice", "c1", "000002", time.Now()); r.Reason == ReasonLocked {
		t.Fatalf("locked after 2 failures with limit 2 (accepts must not count): %+v", r)
	}
	if r := b.verify(ctx, "alice", "c1", "000003", time.Now()); r.Reason != ReasonLocked {
		t.Fatalf("third failure: %+v, want locked", r)
	}
}

// One client exhausting its own limit does not lock the account for another
// client; enough clients reach the account limit and lock everybody.
func TestLimiterClientVersusAccount(t *testing.T) {
	b := withLimiter(newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true}),
		LimiterConfig{LimitAccount: 6, LimitClient: 3, PeriodMs: 60_000})
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		b.verify(ctx, "victim", "attacker-1", "000000", time.Now())
	}
	if r := b.verify(ctx, "victim", "attacker-1", "000000", time.Now()); r.Reason != ReasonLocked {
		t.Fatalf("attacker-1 not locked: %+v", r)
	}
	if r := b.verify(ctx, "victim", "user", codeFor("victim", b.blockCache[3]), time.Now()); !r.Valid {
		t.Fatalf("legitimate client locked out by one attacker: %+v", r)
	}
	for i := 0; i < 3; i++ {
		b.verify(ctx, "victim", "attacker-2", "000000", time.Now())
	}
	if r := b.verify(ctx, "victim", "user", codeFor("victim", b.blockCache[2]), time.Now()); r.Reason != ReasonLocked {
		t.Fatalf("account limit not reached by two attackers: %+v", r)
	}
}

func TestMemoryLimiterPeriodExpires(t *testing.T) {
	l := NewMemoryLimiter()
	now := time.Unix(1_000_000, 0)
	l.now = func() time.Time { return now }
	keys := []LimitKey{{Key: "k", Limit: 2, Period: time.Minute}}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if ok, _, _ := l.Acquire(ctx, keys); !ok {
			t.Fatalf("attempt %d refused", i)
		}
	}
	ok, wait, _ := l.Acquire(ctx, keys)
	if ok || wait != time.Minute {
		t.Fatalf("third attempt: ok=%v wait=%s", ok, wait)
	}
	now = now.Add(time.Minute)
	if ok, _, _ := l.Acquire(ctx, keys); !ok {
		t.Fatal("still locked after the period")
	}
}

// Limiter disabled: no keys, no lock.
func TestLimiterDisabled(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true})
	for i := 0; i < 50; i++ {
		if r := b.verify(context.Background(), "x", "c1", "000000", time.Now()); r.Reason == ReasonLocked {
			t.Fatal("locked with the limiter disabled")
		}
	}
}

// interferingStore simulates a concurrent request that accepts another height
// between ReadLast and the CAS of the request under test.
type interferingStore struct {
	*MemoryStore
	once  sync.Once
	other uint64
}

func (s *interferingStore) CompareAndSet(ctx context.Context, a string, old, new uint64) (bool, error) {
	interfered := false
	s.once.Do(func() {
		s.MemoryStore.last[a] = s.other
		interfered = true
	})
	if interfered {
		return false, nil
	}
	return s.MemoryStore.CompareAndSet(ctx, a, old, new)
}

// A CAS lost against a concurrent accept of a LOWER height is retried, so the
// valid higher code is accepted instead of being rejected as a replay.
func TestCASRetryAfterLowerConcurrentAccept(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true})
	e := b.blockCache[1] // height 105
	b.store = &interferingStore{MemoryStore: NewMemoryStore(), other: e.Height - 2}
	r := b.verify(context.Background(), "kim", "c1", codeFor("kim", e), time.Now())
	if !r.Valid || r.CASRetries != 1 {
		t.Fatalf("got %+v, want accept after one retry", r)
	}
}

// A CAS lost against a concurrent accept of the same or a higher height stays
// a replay.
func TestCASLostAgainstHigherIsReplay(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true})
	e := b.blockCache[3]
	b.store = &interferingStore{MemoryStore: NewMemoryStore(), other: e.Height}
	if r := b.verify(context.Background(), "lee", "c1", codeFor("lee", e), time.Now()); r.Valid || r.Reason != ReasonReplay {
		t.Fatalf("got %+v, want replay", r)
	}
}

// A digit match on an already consumed block does not hide a valid newer
// candidate with the same code (the scan continues).
func TestConsumedCollisionDoesNotHideValidCandidate(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true})
	// Test-only: give the newer block the consumed block's hash, so both
	// candidates produce the same digits.
	b.blockCache[1].Hash = b.blockCache[4].Hash
	ctx := context.Background()
	code := codeFor("may", b.blockCache[4])
	if r := b.verify(ctx, "may", "c1", code, time.Now()); !r.Valid || r.Height != b.blockCache[4].Height {
		t.Fatalf("first: %+v", r)
	}
	if r := b.verify(ctx, "may", "c1", code, time.Now()); !r.Valid || r.Height != b.blockCache[1].Height {
		t.Fatalf("second: %+v, want accept on the newer block", r)
	}
}

func TestTOTPWindowAndReplay(t *testing.T) {
	b := newTestChain(RuntimeConfig{ReplayCheck: true, TOTPStepMs: 30_000, TOTPWindow: 1})
	ctx := context.Background()
	secret := DeriveSecret("m", "tina")
	// Server time in the middle of a step, so +-30 s lands on the neighbours.
	now := time.Unix(1_700_000_015, 0)
	for _, tc := range []struct {
		skew time.Duration
		ok   bool
	}{{-60 * time.Second, false}, {-30 * time.Second, true}, {0, true}, {30 * time.Second, true}, {60 * time.Second, false}} {
		acct := "tina" + tc.skew.String()
		code := TOTPCodeAt(now.Add(tc.skew), 30*time.Second, DeriveSecret("m", acct))
		if r := b.verifyTOTP(ctx, acct, "c1", code, now); r.Valid != tc.ok {
			t.Errorf("skew %s: %+v, want valid=%v", tc.skew, r, tc.ok)
		}
	}
	code := TOTPCodeAt(now, 30*time.Second, secret)
	if r := b.verifyTOTP(ctx, "tina", "c1", code, now); !r.Valid {
		t.Fatalf("first: %+v", r)
	}
	if r := b.verifyTOTP(ctx, "tina", "c1", code, now); r.Reason != ReasonReplay {
		t.Fatalf("replay: %+v", r)
	}
	// The previous step is now below the consumed one.
	prev := TOTPCodeAt(now.Add(-30*time.Second), 30*time.Second, secret)
	if r := b.verifyTOTP(ctx, "tina", "c1", prev, now); r.Valid {
		t.Fatalf("older step accepted after a newer one: %+v", r)
	}
	// The server clock offset hook shifts the server's step.
	b.rt.ClockOffsetMs = 60_000
	if r := b.verifyTOTP(ctx, "tina2", "c1", TOTPCodeAt(now, 30*time.Second, DeriveSecret("m", "tina2")), now); r.Valid {
		t.Fatalf("server 60 s ahead still accepted: %+v", r)
	}
}

func TestHOTPLookahead(t *testing.T) {
	b := newTestChain(RuntimeConfig{ReplayCheck: true, HOTPLookahead: 10})
	ctx := context.Background()
	s := DeriveSecret("m", "hal")
	if r := b.verifyHOTP(ctx, "hal", "c1", CounterCode(10, s), time.Now()); r.Valid {
		t.Fatalf("counter 10 accepted with look-ahead 10 from 0: %+v", r)
	}
	if r := b.verifyHOTP(ctx, "hal", "c1", CounterCode(9, s), time.Now()); !r.Valid || r.Offset != 9 {
		t.Fatalf("counter 9: %+v", r)
	}
	if r := b.verifyHOTP(ctx, "hal", "c1", CounterCode(9, s), time.Now()); r.Valid {
		t.Fatalf("counter 9 reused: %+v", r)
	}
	// Resynchronized: 10..19 is the new range.
	if r := b.verifyHOTP(ctx, "hal", "c1", CounterCode(19, s), time.Now()); !r.Valid {
		t.Fatalf("counter 19 after resync: %+v", r)
	}
	// An unused captured code stays valid until a later one is used.
	captured := CounterCode(25, s)
	if r := b.verifyHOTP(ctx, "hal", "c1", captured, time.Now().Add(24*time.Hour)); !r.Valid {
		t.Fatalf("captured unused code rejected a day later: %+v", r)
	}
}

func TestReadyGatesOnFloor(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, StartupFloor: true})
	b.cfg.ReadyOffset = 3
	tip := b.blockCache[0].Height
	b.floor.Store(tip - 3)
	b.floorSet.Store(true)
	rec := httptest.NewRecorder()
	b.Ready(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("tip = floor+3: HTTP %d, want 503", rec.Code)
	}
	b.floor.Store(tip - 4)
	rec = httptest.NewRecorder()
	b.Ready(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("tip = floor+4: HTTP %d, want 200: %s", rec.Code, rec.Body)
	}
}

func TestClientIDHeaderOnlyWhenTrusted(t *testing.T) {
	b := newTestChain(RuntimeConfig{})
	r := httptest.NewRequest(http.MethodPost, "/verify", nil)
	r.RemoteAddr = "10.0.0.7:5555"
	r.Header.Set("X-Client-ID", "spoofed")
	if got := b.clientID(r); got != "10.0.0.7" {
		t.Fatalf("untrusted header used: %q", got)
	}
	b.cfg.TrustClientHeader = true
	if got := b.clientID(r); got != "spoofed" {
		t.Fatalf("trusted header ignored: %q", got)
	}
}
