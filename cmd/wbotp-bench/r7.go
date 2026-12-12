package main

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R7 — reorg handling on anvil.
//
// reorg_verify: with the cache frozen at tip T, pick ℓ inside the reorged range
// (ℓ = T − min(c, depth−1)), reorg depth blocks, then submit codes from the old
// and the new fork, before and after a cache refresh (fresh account each).
// Expected: before refresh old=accept new=no_match; after refresh the reverse.
//
// mixed_refresh: the server is slowed down between header fetches and a reorg
// is triggered while a refresh is in flight; the parent-hash check should
// detect the mix and retry, and the final cache must match the canonical chain.
// A depth-1 reorg that happens after the tip was fetched replaces only the tip,
// so its parent link is intact: the check cannot see it (expected limitation).
//
// reorg_after_accept: one account accepts a code at height ℓ on the old fork,
// the chain is reorganized over ℓ, one block is mined and the cache refreshed.
// The same account then submits the new fork's code at ℓ (expected: replay,
// because the height is consumed) and at ℓ+1 (expected: accept).
var r7Extra = []string{"depth", "timing", "fork", "parent_check", "block_height", "hash_changed", "cache_consistent", "account_id"}

func runR7(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r7", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	serverURL := fs.String("server", "http://wbotp-server:8080", "auth server")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC")
	depths := fs.String("depths", "1,2,3,5", "reorg depths")
	trials := fs.Int("trials", 20, "trials per depth and test")
	c := fs.Int("c", 3, "client offset c")
	stepDelay := fs.Int64("step-delay-ms", 300, "server delay between header fetches in mixed_refresh")
	_ = fs.Parse(args)
	if err := cm.finish("R7"); err != nil {
		return err
	}
	ds, err := parseInts(*depths)
	if err != nil {
		return err
	}
	srv := bench.NewServer(*serverURL, nil)
	anvil, err := bench.DialAnvil(*anvilURL)
	if err != nil {
		return err
	}
	_ = anvil.SetIntervalMining(ctx, 0)
	if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{Window: bench.IntP(7), Frozen: bench.BoolP(true),
		MaxCacheAgeMs: bench.Int64P(0), MaxBlockAgeMs: bench.Int64P(0), ReplayCheck: bench.BoolP(true), RefreshStepDelayMs: bench.Int64P(0)}); err != nil {
		return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
	}
	defer srv.SetConfig(context.Background(), bench.RuntimeConfig{Frozen: bench.BoolP(false),
		MaxCacheAgeMs: bench.Int64P(36000), MaxBlockAgeMs: bench.Int64P(120000), RefreshStepDelayMs: bench.Int64P(0)})

	raw, err := bench.OpenRaw(cm.path("raw.csv"), r7Extra)
	if err != nil {
		return err
	}
	defer raw.Close()

	submit := func(t, depth int, timing, fork string, height uint64, hash [32]byte, changed bool, pc string) {
		acct := bench.NewAccount(cm.master, "r7")
		v, verr := srv.Verify(ctx, acct.ID, acct.Code(hash))
		r := bench.Row{RunID: cm.runID, Rep: 1, Iter: t, Op: "reorg_verify", Chain: cm.chain, Node: "anvil",
			Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
			Extra: map[string]any{"depth": depth, "timing": timing, "fork": fork, "parent_check": pc,
				"block_height": height, "hash_changed": changed, "account_id": acct.ID}}
		if verr != nil {
			r.Outcome, r.Reason = bench.Reject, "error"
		}
		raw.Write(r)
	}

	for _, d := range ds {
		logf("depth %d: reorg_verify x%d", d, *trials)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			if err := anvil.Mine(ctx, 10); err != nil {
				return err
			}
			res, err := srv.Refresh(ctx)
			if err != nil {
				return err
			}
			T := int(res.Tip)
			l := uint64(T - min(*c, d-1))
			oldHash, err := anvil.HashAt(ctx, l)
			if err != nil {
				return err
			}
			if err := anvil.Reorg(ctx, d); err != nil {
				return fmt.Errorf("anvil_reorg: %w", err)
			}
			newHash, err := anvil.HashAt(ctx, l)
			if err != nil {
				return err
			}
			changed := oldHash != newHash
			submit(t, d, "before_refresh", "old", l, oldHash, changed, "")
			submit(t, d, "before_refresh", "new", l, newHash, changed, "")
			res, err = srv.Refresh(ctx)
			pc := "pass"
			if err != nil || res.ParentMismatches > 0 {
				pc = "fail"
			}
			submit(t, d, "after_refresh", "old", l, oldHash, changed, pc)
			submit(t, d, "after_refresh", "new", l, newHash, changed, pc)
		}

		logf("depth %d: reorg_after_accept x%d", d, *trials)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			if err := anvil.Mine(ctx, 10); err != nil {
				return err
			}
			res, err := srv.Refresh(ctx)
			if err != nil {
				return err
			}
			T := int(res.Tip)
			l := uint64(T - min(*c, d-1))
			oldHash, err := anvil.HashAt(ctx, l)
			if err != nil {
				return err
			}
			acct := bench.NewAccount(cm.master, "r7a")
			one := func(step, fork string, height uint64, hash [32]byte, changed bool) {
				v, verr := srv.Verify(ctx, acct.ID, acct.Code(hash))
				r := bench.Row{RunID: cm.runID, Rep: 1, Iter: t, Op: "reorg_after_accept", Chain: cm.chain, Node: "anvil",
					Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
					Extra: map[string]any{"depth": d, "timing": step, "fork": fork, "block_height": height,
						"hash_changed": changed, "account_id": acct.ID}}
				if verr != nil {
					r.Outcome, r.Reason = bench.Reject, "error"
				}
				raw.Write(r)
			}
			one("accept_old", "old", l, oldHash, true)
			if err := anvil.Reorg(ctx, d); err != nil {
				return fmt.Errorf("anvil_reorg: %w", err)
			}
			if err := anvil.Mine(ctx, 1); err != nil {
				return err
			}
			if _, err := srv.Refresh(ctx); err != nil {
				return err
			}
			newHash, err := anvil.HashAt(ctx, l)
			if err != nil {
				return err
			}
			nextHash, err := anvil.HashAt(ctx, l+1)
			if err != nil {
				return err
			}
			one("new_same_height", "new", l, newHash, oldHash != newHash)
			one("new_next_height", "new", l+1, nextHash, true)
		}

		logf("depth %d: mixed_refresh x%d (step delay %d ms)", d, *trials, *stepDelay)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			if err := anvil.Mine(ctx, 10); err != nil {
				return err
			}
			if _, err := srv.Refresh(ctx); err != nil {
				return err
			}
			if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{RefreshStepDelayMs: stepDelay}); err != nil {
				return err
			}
			type result struct {
				res bench.CacheResult
				err error
			}
			ch := make(chan result, 1)
			start := time.Now()
			go func() {
				r, err := srv.Refresh(ctx)
				ch <- result{r, err}
			}()
			// The tip is fetched immediately; reorg before the next header fetch.
			_ = sleepCtx(ctx, time.Duration(*stepDelay/2)*time.Millisecond)
			if err := anvil.Reorg(ctx, d); err != nil {
				return fmt.Errorf("anvil_reorg: %w", err)
			}
			out := <-ch
			if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{RefreshStepDelayMs: bench.Int64P(0)}); err != nil {
				return err
			}
			pc := "pass"
			if out.res.ParentMismatches > 0 {
				pc = "fail"
			}
			consistent, err := cacheMatchesChain(ctx, srv, anvil)
			if err != nil {
				return err
			}
			reason := ""
			if out.err != nil {
				reason = "error"
			}
			raw.Write(bench.Row{RunID: cm.runID, Rep: 1, Iter: t, Op: "mixed_refresh", Chain: cm.chain, Node: "anvil",
				Reason: reason, LatencyMs: out.res.RoundTripMs, TS: start,
				Extra: map[string]any{"depth": d, "parent_check": pc, "cache_consistent": consistent, "block_height": out.res.Tip}})
		}
	}
	return raw.Flush()
}

// cacheMatchesChain compares the server cache with anvil's canonical chain.
func cacheMatchesChain(ctx context.Context, srv *bench.Server, anvil *bench.Anvil) (bool, error) {
	b, err := srv.Blocks(ctx)
	if err != nil {
		return false, err
	}
	for _, e := range b.Blocks {
		h, err := anvil.HashAt(ctx, e.Height)
		if err != nil {
			return false, err
		}
		if h != e.Hash {
			return false, nil
		}
	}
	return true, nil
}

func summarizeR7(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	depthSet := map[int]bool{}
	for _, r := range rs {
		depthSet[r.I("depth")] = true
	}
	depths := sortedKeys(depthSet)

	cell := func(sel []bench.Record) string {
		if len(sel) == 0 {
			return "–"
		}
		rej := bench.Filter(sel, func(r bench.Record) bool { return r["outcome"] != bench.Accept })
		if len(rej) == 0 {
			return fmt.Sprintf("accept %d/%d", bench.CountAccept(sel), len(sel))
		}
		return fmt.Sprintf("accept %d/%d (reject: %s)", bench.CountAccept(sel), len(sel), countBy(rej, "reason"))
	}
	t := bench.NewTable("Kedalaman", "Kode dari fork", "Sebelum refresh", "Sesudah refresh", "Harapan", "Parent-hash mendeteksi campuran", "Cache konsisten setelah refresh campuran")
	allOK := true
	var notes []string
	for _, d := range depths {
		mixed := bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "mixed_refresh" && r.I("depth") == d })
		det := len(bench.Filter(mixed, func(r bench.Record) bool { return r["parent_check"] == "fail" }))
		cons := len(bench.Filter(mixed, func(r bench.Record) bool { return r.B("cache_consistent") }))
		if cons != len(mixed) {
			allOK = false
			notes = append(notes, fmt.Sprintf("cache tidak konsisten pada kedalaman %d (%d/%d)", d, len(mixed)-cons, len(mixed)))
		}
		for _, fork := range []string{"old", "new"} {
			sel := func(timing string) []bench.Record {
				return bench.Filter(rs, func(r bench.Record) bool {
					return r["op"] == "reorg_verify" && r.I("depth") == d && r["fork"] == fork && r["timing"] == timing
				})
			}
			before, after := sel("before_refresh"), sel("after_refresh")
			wantBefore, wantAfter := fork == "old", fork == "new"
			ok := bench.CountAccept(before) == boolN(wantBefore, len(before)) && bench.CountAccept(after) == boolN(wantAfter, len(after))
			if !ok {
				allOK = false
				notes = append(notes, fmt.Sprintf("kedalaman %d fork %s", d, fork))
			}
			forkLabel := map[string]string{"old": "lama", "new": "baru"}[fork]
			exp := map[string]string{"old": "accept → reject", "new": "reject → accept"}[fork]
			pc, cc := "", ""
			if fork == "old" {
				pc = fmt.Sprintf("ya %d/%d", det, len(mixed))
				cc = fmt.Sprintf("%d/%d", cons, len(mixed))
			}
			t.Add(fmt.Sprint(d), forkLabel, cell(before), cell(after), exp, pc, cc)
		}
	}
	unchanged := len(bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "reorg_verify" && r["hash_changed"] == "0" }))

	aa := bench.NewTable("Kedalaman", "Accept fork lama di ℓ", "Fork baru di ℓ (akun sama)", "Fork baru di ℓ+1 (akun sama)", "Harapan")
	for _, d := range depths {
		sel := func(step string) []bench.Record {
			return bench.Filter(rs, func(r bench.Record) bool {
				return r["op"] == "reorg_after_accept" && r.I("depth") == d && r["timing"] == step
			})
		}
		a, same, next := sel("accept_old"), sel("new_same_height"), sel("new_next_height")
		if len(a) == 0 {
			continue
		}
		if bench.CountAccept(a) != len(a) || bench.CountAccept(same) != 0 || bench.CountAccept(next) != len(next) {
			allOK = false
			notes = append(notes, fmt.Sprintf("reorg_after_accept kedalaman %d", d))
		}
		aa.Add(fmt.Sprint(d), cell(a), cell(same), cell(next), "accept; replay; accept")
	}

	var rep bench.Report
	rep.Header(header(dir, "R7 — Uji reorg", rs, "7", "3", verdict(allOK, strings.Join(notes, "; "))))
	rep.P("Blok ℓ dipilih di dalam rentang reorg: ℓ = T − min(c, kedalaman − 1). Akun baru per kiriman. Kolom parent-hash: refresh yang dilambatkan lalu di-reorg di tengah jalan; \"ya x/y\" = ketidakcocokan terdeteksi lalu di-retry.")
	rep.Table(t)
	rep.H2("Reorg sesudah accept pada akun yang sama")
	rep.P("Akun yang sama menerima kode fork lama di ℓ, lalu chain di-reorg melewati ℓ, satu blok ditambang, dan cache di-refresh.")
	rep.Table(aa)
	rep.P("Catatan: reorg kedalaman 1 yang terjadi setelah tip diambil hanya mengganti tip, sehingga rantai parent tetap utuh dan cek parent-hash tidak bisa mendeteksinya. Kolom \"cache konsisten\" menunjukkan apakah cache akhirnya sama dengan chain kanonik.")
	if unchanged > 0 {
		rep.P("**Peringatan:** %d kiriman memakai blok yang hash-nya tidak berubah setelah reorg (anvil_reorg tanpa transaksi pengganti); baris ini tidak menguji reorg.", unchanged)
	}
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}

func boolN(b bool, n int) int {
	if b {
		return n
	}
	return 0
}
