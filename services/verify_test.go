package services

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func testChain(n int) []BlockEntry {
	// Newest first, heights 100+n-1 … 100.
	out := make([]BlockEntry, n)
	for i := 0; i < n; i++ {
		h := uint64(100 + n - 1 - i)
		out[i] = BlockEntry{Height: h, Hash: common.BytesToHash(crypto.Keccak256([]byte{byte(h)}))}
	}
	return out
}

func newTestChain(rt RuntimeConfig) *Blockchain {
	b := &Blockchain{
		cfg:   Config{MasterSecret: "m", RefreshAttempts: 1},
		store: NewMemoryStore(),
		rt:    rt,
	}
	b.blockCache = testChain(7)
	b.lastSyncOK = time.Now()
	return b
}

func codeFor(account string, e BlockEntry) string {
	return HashToTOTP(e.Hash, DeriveSecret("m", account))
}

func TestVerifyAcceptThenReplay(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true})
	ctx := context.Background()
	e := b.blockCache[3]
	code := codeFor("alice", e)

	r := b.verify(ctx, "alice", "c1", code, time.Now())
	if !r.Valid || r.Height != e.Height {
		t.Fatalf("first use: %+v", r)
	}
	r = b.verify(ctx, "alice", "c1", code, time.Now())
	if r.Valid || r.Reason != ReasonReplay {
		t.Fatalf("second use: %+v", r)
	}
	// An older block than the consumed one is a replay too.
	r = b.verify(ctx, "alice", "c1", codeFor("alice", b.blockCache[5]), time.Now())
	if r.Valid || r.Reason != ReasonReplay {
		t.Fatalf("older block: %+v", r)
	}
	// A newer block is accepted.
	r = b.verify(ctx, "alice", "c1", codeFor("alice", b.blockCache[1]), time.Now())
	if !r.Valid {
		t.Fatalf("newer block: %+v", r)
	}
	// Other accounts are independent.
	r = b.verify(ctx, "bob", "c1", codeFor("bob", e), time.Now())
	if !r.Valid {
		t.Fatalf("other account: %+v", r)
	}
}

func TestVerifyConcurrentDuplicatesExactlyOne(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true})
	code := codeFor("carol", b.blockCache[2])
	var accepted atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if b.verify(context.Background(), "carol", "c1", code, time.Now()).Valid {
				accepted.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("accepted %d, want 1", accepted.Load())
	}
}

func TestVerifyNoMatchStaleAndWindow(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true, MaxCacheAgeMs: 36000})
	ctx := context.Background()
	if r := b.verify(ctx, "dave", "c1", "000000", time.Now()); r.Valid || (r.Reason != ReasonNoMatch && r.Reason != "") {
		// 000000 could collide by chance; only fail on an unexpected reason.
		if r.Reason != ReasonNoMatch {
			t.Fatalf("wrong code: %+v", r)
		}
	}
	if r := b.verify(ctx, "dave", "c1", codeFor("dave", b.blockCache[0]), time.Now().Add(37*time.Second)); r.Reason != ReasonStaleCache {
		t.Fatalf("stale: %+v", r)
	}
	// Window 3: the 4th newest block is outside.
	b.rt.Window = 3
	if r := b.verify(ctx, "erin", "c1", codeFor("erin", b.blockCache[3]), time.Now()); r.Valid {
		t.Fatalf("outside window accepted: %+v", r)
	}
	if r := b.verify(ctx, "erin", "c1", codeFor("erin", b.blockCache[2]), time.Now()); !r.Valid {
		t.Fatalf("inside window rejected: %+v", r)
	}
}

func TestVerifyReplayCheckOff(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: false})
	code := codeFor("frank", b.blockCache[4])
	for i := 0; i < 3; i++ {
		if r := b.verify(context.Background(), "frank", "c1", code, time.Now()); !r.Valid {
			t.Fatalf("use %d rejected with replay check off: %+v", i, r)
		}
	}
}

func TestDeriveSecretLegacy(t *testing.T) {
	if DeriveSecret("supersecret", "") != "supersecret" {
		t.Fatal("empty account must map to the master secret")
	}
	if DeriveSecret("m", "a") == DeriveSecret("m", "b") {
		t.Fatal("accounts must get different secrets")
	}
}

// timedChain returns a window whose newest block was produced `tipAge` ago and
// whose blocks are 12 s apart.
func timedChain(n int, now time.Time, tipAge time.Duration) []BlockEntry {
	out := testChain(n)
	for i := range out {
		out[i].Time = uint64(now.Add(-tipAge - time.Duration(i)*12*time.Second).Unix())
	}
	return out
}

// The reviewer's counterexample: a feed that keeps answering with the same
// valid window, so every refresh succeeds and the cache never ages. Without a
// block-age bound an unused code stays acceptable indefinitely; with L_max it
// is refused once its block is older than L_max.
func TestFrozenButResponsiveFeed(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name      string
		maxAge    int64
		wantValid bool
		reason    string
	}{
		{"legacy (no block-age bound)", 0, true, ""},
		{"L_max = 120 s", 120_000, false, ReasonStaleChain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true, MaxCacheAgeMs: 36000, MaxBlockAgeMs: tc.maxAge})
			b.blockCache = timedChain(7, now, 6*time.Second)
			later := now.Add(600 * time.Second)
			b.lastSyncOK = later.Add(-time.Second) // refreshes keep succeeding
			r := b.verify(context.Background(), "gina", "c1", codeFor("gina", b.blockCache[3]), later)
			if r.Valid != tc.wantValid || r.Reason != tc.reason {
				t.Fatalf("got %+v", r)
			}
		})
	}
}

func TestPerEntryExpiry(t *testing.T) {
	now := time.Now()
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true, MaxBlockAgeMs: 60_000})
	b.blockCache = timedChain(7, now, 5*time.Second) // ages 5, 17, 29, 41, 53, 65, 77 s
	if r := b.verify(context.Background(), "hank", "c1", codeFor("hank", b.blockCache[5]), now); r.Valid || r.Reason != ReasonExpired {
		t.Fatalf("65 s old block: %+v", r)
	}
	if r := b.verify(context.Background(), "hank", "c1", codeFor("hank", b.blockCache[4]), now); !r.Valid || r.BlockAgeMs < 52_000 {
		t.Fatalf("53 s old block: %+v", r)
	}
}

func TestClockSkew(t *testing.T) {
	now := time.Now()
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true, MaxBlockAgeMs: 120_000, MaxClockSkewMs: 15_000})
	b.blockCache = timedChain(7, now, 2*time.Second)
	code := codeFor("ivy", b.blockCache[2])
	// Server clock 60 s behind the chain: the tip looks 58 s in the future.
	b.rt.ClockOffsetMs = -60_000
	if r := b.verify(context.Background(), "ivy", "c1", code, now); r.Valid || r.Reason != ReasonClockSkew {
		t.Fatalf("clock behind: %+v", r)
	}
	// Server clock 5 min ahead: every block looks too old.
	b.rt.ClockOffsetMs = 300_000
	if r := b.verify(context.Background(), "ivy", "c1", code, now); r.Valid || r.Reason != ReasonStaleChain {
		t.Fatalf("clock ahead: %+v", r)
	}
	b.rt.ClockOffsetMs = 0
	if r := b.verify(context.Background(), "ivy", "c1", code, now); !r.Valid {
		t.Fatalf("correct clock: %+v", r)
	}
}

// A restart loses an in-memory store. With the startup floor the new process
// refuses every block at or below the first tip it sees, so the code accepted
// before the restart is not accepted again; without it, it is.
func TestStartupFloorAfterRestart(t *testing.T) {
	ctx := context.Background()
	for _, floorOn := range []bool{false, true} {
		rt := RuntimeConfig{Window: 7, ReplayCheck: true, StartupFloor: floorOn}
		before := newTestChain(rt)
		code := codeFor("jack", before.blockCache[3])
		if r := before.verify(ctx, "jack", "c1", code, time.Now()); !r.Valid {
			t.Fatalf("first use: %+v", r)
		}
		after := newTestChain(rt) // fresh process: new memory store, same chain
		after.floor.Store(after.blockCache[0].Height)
		r := after.verify(ctx, "jack", "c1", code, time.Now())
		if floorOn && (r.Valid || r.Reason != ReasonBelowFloor) {
			t.Fatalf("floor on: replay after restart: %+v", r)
		}
		if !floorOn && !r.Valid {
			t.Fatalf("floor off: expected the replay to succeed (documents the gap): %+v", r)
		}
	}
}
