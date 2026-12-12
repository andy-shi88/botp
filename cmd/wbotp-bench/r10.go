package main

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R10 — freshness under a stale-but-responsive chain view (anvil).
//
// stall: anvil mines one block every -block-time seconds with wall-clock
// timestamps, then stops. anvil keeps answering with the same head, so every
// refresh succeeds and the cache never ages: the case of review round 3, §3.
// For every entry of the frozen window, a fresh account submits an unused code
// every -poll until it is rejected or -horizon has passed. Two conditions:
//
//	legacy  max_block_age = 0 (the submitted version: only the cache age)
//	lmax    max_block_age = L_max (header-timestamp bound)
//
// After each stall, mining resumes and the time to the next accepted fresh code
// is recorded (recovery).
//
// clock: with the chain live, the server clock is shifted (admin hook
// clock_offset_ms) and fresh codes are submitted; then the chain is stalled and
// the clock is rolled back, to measure what a combined attack can still do.
var r10Extra = []string{"cond", "phase", "trial", "entry", "block_height", "block_age_s", "t_since_stall_s",
	"cache_age_ms", "tip_age_ms", "clock_offset_s", "account_id", "lmax_s"}

func runR10(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r10", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	serverURL := fs.String("server", "http://wbotp-server:8080", "auth server")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC")
	c := fs.Uint64("c", 3, "client offset c")
	lmax := fs.Duration("lmax", 120*time.Second, "L_max for the lmax condition")
	skew := fs.Duration("skew", 15*time.Second, "max clock skew (future-timestamp check)")
	blockTime := fs.Int("block-time", 12, "anvil interval mining (s)")
	poll := fs.Duration("poll", time.Second, "probe interval")
	horizon := fs.Duration("horizon", 600*time.Second, "stop probing a stall after this long")
	trials := fs.Int("trials", 3, "stalls per condition")
	conds := fs.String("conds", "legacy,lmax", "conditions for the stall test")
	legacyTrials := fs.Int("legacy-trials", 1, "stalls for the legacy condition")
	only := fs.String("only", "stall,clock", "parts to run")
	offsets := fs.String("offsets", "-60,-20,-10,+10,+60,+150", "server clock offsets (s) for the clock test")
	rollback := fs.Int("rollback", 60, "clock rollback (s) during a stall in the combined test")
	_ = fs.Parse(args)
	if err := cm.finish("R10"); err != nil {
		return err
	}
	srv := bench.NewServer(*serverURL, nil)
	anvil, err := bench.DialAnvil(*anvilURL)
	if err != nil {
		return err
	}
	raw, err := bench.OpenRaw(cm.path("raw.csv"), r10Extra)
	if err != nil {
		return err
	}
	defer raw.Close()
	defer srv.SetConfig(context.Background(), bench.RuntimeConfig{ClockOffsetMs: bench.Int64P(0)})

	setCond := func(maxAge time.Duration) error {
		_, err := srv.SetConfig(ctx, bench.RuntimeConfig{Window: bench.IntP(7), Frozen: bench.BoolP(false),
			MaxCacheAgeMs: bench.Int64P(36000), MaxBlockAgeMs: bench.Int64P(maxAge.Milliseconds()),
			MaxClockSkewMs: bench.Int64P(skew.Milliseconds()), ReplayCheck: bench.BoolP(true),
			ClockOffsetMs: bench.Int64P(0)})
		return err
	}
	// warm mines with wall-clock timestamps until the cache holds w fresh blocks.
	warm := func() error {
		if err := anvil.SetIntervalMining(ctx, *blockTime); err != nil {
			return err
		}
		deadline := time.Now().Add(time.Duration(*blockTime*10) * time.Second)
		for time.Now().Before(deadline) {
			if _, err := srv.Refresh(ctx); err == nil {
				b, err := srv.Blocks(ctx)
				// Every entry, not only the tip, must have been mined after the
				// last stall, so each stall starts from the same window phase.
				if err == nil && len(b.Blocks) >= 7 && b.TipAgeMs < float64(*blockTime*1000+2000) {
					oldest := time.Since(time.Unix(int64(b.Blocks[len(b.Blocks)-1].Time), 0))
					if oldest < time.Duration(7**blockTime+3)*time.Second {
						return nil
					}
				}
			}
			if err := sleepCtx(ctx, time.Second); err != nil {
				return err
			}
		}
		return fmt.Errorf("cache did not fill with fresh blocks")
	}
	probe := func(acct bench.Account, e bench.BlockEntry) (bench.VerifyResult, error) {
		return srv.Verify(ctx, acct.ID, acct.Code(e.Hash))
	}
	write := func(cond, phase string, trial, entry int, e bench.BlockEntry, v bench.VerifyResult, verr error,
		stall time.Time, offset time.Duration, acct string) {
		row := bench.Row{RunID: cm.runID, Rep: 1, Iter: trial, Op: phase, Chain: cm.chain, Node: "anvil",
			Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
			Extra: map[string]any{"cond": cond, "phase": phase, "trial": trial, "entry": entry, "block_height": e.Height,
				"block_age_s":  v.Sent.Add(offset).Sub(time.Unix(int64(e.Time), 0)).Seconds(),
				"cache_age_ms": v.CacheAgeMs, "tip_age_ms": v.TipAgeMs, "clock_offset_s": offset.Seconds(), "account_id": acct,
				"lmax_s": lmax.Seconds()}}
		if !stall.IsZero() {
			row.Extra["t_since_stall_s"] = v.Sent.Sub(stall).Seconds()
		}
		if verr != nil {
			row.Outcome, row.Reason = bench.Reject, "error"
		}
		raw.Write(row)
	}
	// recover resumes mining and probes fresh codes on anvil's tip−c.
	recoverChain := func(cond string, trial int) error {
		resumed := time.Now()
		if err := anvil.SetIntervalMining(ctx, *blockTime); err != nil {
			return err
		}
		for time.Since(resumed) < 5*time.Minute && ctx.Err() == nil {
			tip, err := anvil.Tip(ctx)
			if err != nil {
				return err
			}
			h := tip.Number.Uint64() - *c
			hdr, err := anvil.Eth.HeaderByNumber(ctx, bigU(h))
			if err != nil {
				return err
			}
			e := bench.BlockEntry{Height: h, Hash: hdr.Hash(), Time: hdr.Time}
			acct := bench.NewAccount(cm.master, "r10r")
			v, verr := probe(acct, e)
			write(cond, "recovery", trial, -1, e, v, verr, resumed, 0, acct.ID)
			if v.Valid {
				logf("  recovered %.1fs after mining resumed", time.Since(resumed).Seconds())
				return nil
			}
			_ = sleepCtx(ctx, *poll)
		}
		return nil
	}

	parts := map[string]bool{}
	for _, p := range splitList(*only) {
		parts[p] = true
	}

	if parts["stall"] {
		for _, cond := range splitList(*conds) {
			maxAge, n := *lmax, *trials
			if cond == "legacy" {
				maxAge, n = 0, *legacyTrials
			}
			if err := setCond(maxAge); err != nil {
				return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
			}
			for t := 1; t <= n && ctx.Err() == nil; t++ {
				if err := warm(); err != nil {
					return err
				}
				// Stall right after a block so the window phase is comparable.
				tip0, _ := anvil.Tip(ctx)
				for ctx.Err() == nil {
					tip, _ := anvil.Tip(ctx)
					if tip != nil && tip0 != nil && tip.Number.Cmp(tip0.Number) > 0 {
						break
					}
					_ = sleepCtx(ctx, 200*time.Millisecond)
				}
				if err := anvil.SetIntervalMining(ctx, 0); err != nil {
					return err
				}
				stall := time.Now()
				if _, err := srv.Refresh(ctx); err != nil {
					return err
				}
				b, err := srv.Blocks(ctx)
				if err != nil {
					return err
				}
				logf("%s stall %d: tip %d frozen, probing %d entries every %s", cond, t, b.Tip, len(b.Blocks), *poll)
				alive := map[int]bool{}
				for i := range b.Blocks {
					alive[i] = true
				}
				for len(alive) > 0 && time.Since(stall) < *horizon && ctx.Err() == nil {
					for i, e := range b.Blocks {
						if !alive[i] {
							continue
						}
						acct := bench.NewAccount(cm.master, "r10s")
						v, verr := probe(acct, e)
						write(cond, "stall", t, i, e, v, verr, stall, 0, acct.ID)
						if !v.Valid {
							delete(alive, i)
						}
					}
					_ = sleepCtx(ctx, *poll)
				}
				logf("  %d entries still accepted after %s", len(alive), time.Since(stall).Round(time.Second))
				if err := recoverChain(cond, t); err != nil {
					return err
				}
			}
		}
	}

	if parts["clock"] {
		if err := setCond(*lmax); err != nil {
			return err
		}
		if err := warm(); err != nil {
			return err
		}
		offs, err := parseInts(strings.ReplaceAll(*offsets, "+", ""))
		if err != nil {
			return err
		}
		offs = append(offs, 0)
		for _, o := range offs {
			off := time.Duration(o) * time.Second
			if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ClockOffsetMs: bench.Int64P(off.Milliseconds())}); err != nil {
				return err
			}
			logf("clock offset %+ds", o)
			for k := 1; k <= 10 && ctx.Err() == nil; k++ {
				tip, err := anvil.Tip(ctx)
				if err != nil {
					return err
				}
				h := tip.Number.Uint64() - *c
				hdr, err := anvil.Eth.HeaderByNumber(ctx, bigU(h))
				if err != nil {
					return err
				}
				e := bench.BlockEntry{Height: h, Hash: hdr.Hash(), Time: hdr.Time}
				acct := bench.NewAccount(cm.master, "r10c")
				v, verr := probe(acct, e)
				write("lmax", "clock_live", k, -1, e, v, verr, time.Time{}, off, acct.ID)
				_ = sleepCtx(ctx, 2*time.Second)
			}
		}
		// Combined: stall the chain, wait until the view is refused, then roll
		// the server clock back.
		if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ClockOffsetMs: bench.Int64P(0)}); err != nil {
			return err
		}
		if err := warm(); err != nil {
			return err
		}
		if err := anvil.SetIntervalMining(ctx, 0); err != nil {
			return err
		}
		stall := time.Now()
		if _, err := srv.Refresh(ctx); err != nil {
			return err
		}
		b, err := srv.Blocks(ctx)
		if err != nil {
			return err
		}
		e := b.Blocks[min(int(*c), len(b.Blocks)-1)]
		logf("combined: stalled at tip %d, waiting for the view to be refused", b.Tip)
		var off time.Duration
		rolled := false
		for k := 1; time.Since(stall) < *lmax+time.Duration(*rollback)*time.Second+60*time.Second && ctx.Err() == nil; k++ {
			acct := bench.NewAccount(cm.master, "r10x")
			v, verr := probe(acct, e)
			write("lmax", "combined", k, int(*c), e, v, verr, stall, off, acct.ID)
			if !v.Valid && !rolled && (v.Reason == "stale_chain" || v.Reason == "expired") {
				off, rolled = -time.Duration(*rollback)*time.Second, true
				logf("  refused (%s) after %.0fs; rolling the server clock back %ds", v.Reason, time.Since(stall).Seconds(), *rollback)
				if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ClockOffsetMs: bench.Int64P(off.Milliseconds())}); err != nil {
					return err
				}
			}
			_ = sleepCtx(ctx, *poll)
		}
		if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ClockOffsetMs: bench.Int64P(0)}); err != nil {
			return err
		}
		if err := recoverChain("lmax", 0); err != nil {
			return err
		}
	}
	return raw.Flush()
}

func summarizeR10(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	lmax := 0.0
	for _, r := range rs {
		lmax = max(lmax, r.F("lmax_s"))
	}
	var rep bench.Report
	ok := true
	var notes []string

	// Stall: per condition and trial, for each entry, the last accept and the
	// first reject after the stall.
	t := bench.NewTable("Kondisi", "Stall", "Entry", "Umur blok saat stall (s)", "Terakhir diterima (s sesudah stall)",
		"Ditolak pertama (s sesudah stall)", "Umur blok saat ditolak (s)", "Alasan")
	type key struct {
		cond  string
		trial int
		entry int
	}
	groups := map[key][]bench.Record{}
	var keys []key
	for _, r := range bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "stall" }) {
		k := key{r["cond"], r.I("trial"), r.I("entry")}
		if _, seen := groups[k]; !seen {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], r)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.cond != b.cond {
			return a.cond < b.cond
		}
		if a.trial != b.trial {
			return a.trial < b.trial
		}
		return a.entry < b.entry
	})
	var rejAges []float64
	legacyAlive, legacyMax := 0, 0.0
	for _, k := range keys {
		g := groups[k]
		sort.Slice(g, func(i, j int) bool { return g[i].F("t_since_stall_s") < g[j].F("t_since_stall_s") })
		ageAtStall := g[0].F("block_age_s") - g[0].F("t_since_stall_s")
		lastAcc, firstRej, rejAge, reason := "–", "–", "–", "tidak ditolak"
		for _, r := range g {
			if r["outcome"] == bench.Accept {
				lastAcc = bench.S1(r.F("t_since_stall_s"))
				if k.cond == "legacy" {
					legacyMax = max(legacyMax, r.F("t_since_stall_s"))
				}
			} else {
				firstRej, rejAge, reason = bench.S1(r.F("t_since_stall_s")), bench.S1(r.F("block_age_s")), r["reason"]
				if k.cond == "lmax" {
					rejAges = append(rejAges, r.F("block_age_s"))
					if r.F("block_age_s") < lmax-1 || r.F("block_age_s") > lmax+5 {
						ok = false
						notes = append(notes, fmt.Sprintf("lmax stall %d entry %d ditolak pada umur %.1f s", k.trial, k.entry, r.F("block_age_s")))
					}
				}
				break
			}
		}
		if k.cond == "legacy" && reason == "tidak ditolak" {
			legacyAlive++
		}
		if k.cond == "lmax" && reason == "tidak ditolak" {
			ok = false
			notes = append(notes, fmt.Sprintf("lmax stall %d entry %d tidak pernah ditolak", k.trial, k.entry))
		}
		t.Add(k.cond, fmt.Sprint(k.trial), fmt.Sprint(k.entry), bench.S1(ageAtStall), lastAcc, firstRej, rejAge, reason)
	}

	rec := bench.NewTable("Kondisi", "Stall", "Pulih setelah (s)")
	for _, r := range bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "recovery" && r["outcome"] == bench.Accept }) {
		rec.Add(r["cond"], r["trial"], bench.S1(r.F("t_since_stall_s")))
	}

	clk := bench.NewTable("Offset jam server (s)", "Diterima", "Alasan penolakan")
	offSet := map[int]bool{}
	live := bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "clock_live" })
	for _, r := range live {
		offSet[int(r.F("clock_offset_s"))] = true
	}
	for _, o := range sortedKeys(offSet) {
		sel := bench.Filter(live, func(r bench.Record) bool { return int(r.F("clock_offset_s")) == o })
		rej := bench.Filter(sel, func(r bench.Record) bool { return r["outcome"] != bench.Accept })
		clk.Add(fmt.Sprintf("%+d", o), bench.Ratio(bench.CountAccept(sel), len(sel)), countBy(rej, "reason"))
	}

	comb := bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "combined" })
	combText := "–"
	if len(comb) > 0 {
		var firstRej, reacc, finalRej string
		for _, r := range comb {
			switch {
			case r["outcome"] != bench.Accept && r.F("clock_offset_s") == 0 && firstRej == "":
				firstRej = fmt.Sprintf("%s s (umur blok %s s, %s)", bench.S1(r.F("t_since_stall_s")), bench.S1(r.F("block_age_s")), r["reason"])
			case r["outcome"] == bench.Accept && r.F("clock_offset_s") < 0 && reacc == "":
				reacc = bench.S1(r.F("t_since_stall_s")) + " s"
			}
		}
		finalRej = "–"
		for _, r := range comb {
			if r["outcome"] != bench.Accept && r.F("clock_offset_s") < 0 {
				finalRej = fmt.Sprintf("%s s (umur blok menurut jam server %s s, %s)", bench.S1(r.F("t_since_stall_s")), bench.S1(r.F("block_age_s")), r["reason"])
				break
			}
		}
		combText = fmt.Sprintf("ditolak pertama %s; diterima lagi setelah jam dimundurkan pada %s; ditolak lagi pada %s", firstRej, reacc, finalRej)
	}

	rep.Header(header(dir, "R10 — Freshness saat chain view macet tetapi responsif", rs, "7", "3",
		verdict(ok, strings.Join(notes, "; "))))
	rep.P("anvil menambang satu blok per 12 s dengan timestamp jam dinding, lalu berhenti. anvil tetap menjawab dengan head yang sama, sehingga setiap refresh sukses dan usia cache tidak pernah melewati A = 36 s. Untuk setiap entry window yang beku, akun baru mengirim kode yang belum dipakai setiap 1 s. `legacy` = max_block_age 0 (versi yang direview); `lmax` = L_max = %.0f s.", lmax)
	rep.Table(t)
	rep.P("Legacy: %d entry masih diterima sampai akhir horizon (diterima paling lambat %.0f s sesudah stall). L_max: umur blok saat ditolak median %s s (min %s, maks %s; n = %d).",
		legacyAlive, legacyMax, bench.S1(bench.Median(rejAges)), bench.S1(bench.Min(rejAges)), bench.S1(bench.Max(rejAges)), len(rejAges))
	rep.H2("Pemulihan setelah mining dilanjutkan")
	rep.Table(rec)
	rep.H2("Jam server bergeser, chain hidup")
	rep.Table(clk)
	rep.H2("Serangan gabungan: chain macet + jam server dimundurkan")
	rep.P("%s", combText)
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}
