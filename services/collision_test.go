package services

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// One-time use is per block, not per digit string (paper, Lemma 1). Account
// u172539 (found by search) has the same 6-digit code for heights 102 and 103
// of testChain(7), so that code is good for two accepts: the verifier consumes
// the lowest matching height first.
const (
	collisionAccount = "u172539"
	collisionLow     = 102
	collisionHigh    = 103
)

func collisionCode(t *testing.T, b *Blockchain) string {
	t.Helper()
	codes := map[uint64]string{}
	for _, e := range b.blockCache {
		codes[e.Height] = codeFor(collisionAccount, e)
	}
	if codes[collisionLow] != codes[collisionHigh] {
		t.Fatalf("no collision: %s vs %s", codes[collisionLow], codes[collisionHigh])
	}
	return codes[collisionLow]
}

func TestForcedCollisionSequential(t *testing.T) {
	b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true})
	code := collisionCode(t, b)
	for _, want := range []uint64{collisionLow, collisionHigh} {
		r := b.verify(context.Background(), collisionAccount, "c1", code, time.Now())
		if !r.Valid || r.Height != want {
			t.Fatalf("want accept at %d, got %+v", want, r)
		}
	}
	r := b.verify(context.Background(), collisionAccount, "c1", code, time.Now())
	if r.Valid || r.Reason != ReasonReplay {
		t.Fatalf("third use: %+v", r)
	}
}

func TestForcedCollisionConcurrent(t *testing.T) {
	for round := 0; round < 300; round++ {
		b := newTestChain(RuntimeConfig{Window: 7, ReplayCheck: true})
		code := collisionCode(t, b)
		var mu sync.Mutex
		heights := map[uint64]int{}
		var accepted atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 100; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if r := b.verify(context.Background(), collisionAccount, "c1", code, time.Now()); r.Valid {
					accepted.Add(1)
					mu.Lock()
					heights[r.Height]++
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		// Never more than once per height. Two accepts are typical; one is
		// possible only if every request read the state before the first accept.
		if heights[collisionLow] != 1 || heights[collisionHigh] > 1 || int(accepted.Load()) != heights[collisionLow]+heights[collisionHigh] {
			t.Fatalf("round %d: accepts per height %v", round, heights)
		}
		if accepted.Load() != 2 {
			t.Logf("round %d: %d accept(s)", round, accepted.Load())
		}
	}
}
