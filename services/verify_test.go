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

	r := b.verify(ctx, "alice", code, time.Now())
	if !r.Valid || r.Height != e.Height {
		t.Fatalf("first use: %+v", r)
	}
	r = b.verify(ctx, "alice", code, time.Now())
	if r.Valid || r.Reason != ReasonReplay {
		t.Fatalf("second use: %+v", r)
	}
	// An older block than the consumed one is a replay too.
	r = b.verify(ctx, "alice", codeFor("alice", b.blockCache[5]), time.Now())
	if r.Valid || r.Reason != ReasonReplay {
		t.Fatalf("older block: %+v", r)
	}
	// A newer block is accepted.
	r = b.verify(ctx, "alice", codeFor("alice", b.blockCache[1]), time.Now())
	if !r.Valid {
		t.Fatalf("newer block: %+v", r)
	}
	// Other accounts are independent.
	r = b.verify(ctx, "bob", codeFor("bob", e), time.Now())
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
			if b.verify(context.Background(), "carol", code, time.Now()).Valid {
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
	if r := b.verify(ctx, "dave", "000000", time.Now()); r.Valid || (r.Reason != ReasonNoMatch && r.Reason != "") {
		// 000000 could collide by chance; only fail on an unexpected reason.
		if r.Reason != ReasonNoMatch {
			t.Fatalf("wrong code: %+v", r)
		}
	}
	if r := b.verify(ctx, "dave", codeFor("dave", b.blockCache[0]), time.Now().Add(37*time.Second)); r.Reason != ReasonStaleCache {
		t.Fatalf("stale: %+v", r)
	}
	// Window 3: the 4th newest block is outside.
	b.rt.Window = 3
	if r := b.verify(ctx, "erin", codeFor("erin", b.blockCache[3]), time.Now()); r.Valid {
		t.Fatalf("outside window accepted: %+v", r)
	}
	if r := b.verify(ctx, "erin", codeFor("erin", b.blockCache[2]), time.Now()); !r.Valid {
		t.Fatalf("inside window rejected: %+v", r)
	}
}

func TestVerifyReplayCheckOff(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: false})
	code := codeFor("frank", b.blockCache[4])
	for i := 0; i < 3; i++ {
		if r := b.verify(context.Background(), "frank", code, time.Now()); !r.Valid {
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
