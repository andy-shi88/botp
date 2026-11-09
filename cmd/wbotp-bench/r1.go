package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R1 — replay and atomicity (to-run.md R1), against anvil.
//
//	seq_replay      same code sent twice in a row; expect accept then replay
//	concurrent_dup  K identical requests released together; expect exactly one accept
//	consecutive     after a login, keep trying fresh codes; expect acceptance
//	                within one block interval (anvil interval mining)
var r1Extra = []string{"trial", "attempt", "account_id", "block_height", "wait_s", "block_time_s"}

func runR1(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r1", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	serverURL := fs.String("server", "http://wbotp-server:8080", "auth server")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC")
	c := fs.Uint64("c", 3, "client offset c (client signs block tip−c)")
	trials := fs.Int("trials", 100, "trials for seq_replay and concurrent_dup")
	conc := fs.Int("concurrency", 100, "identical requests per concurrent_dup trial")
	consTrials := fs.Int("consecutive-trials", 30, "trials for consecutive logins")
	blockTime := fs.Int("block-time", 12, "anvil interval mining (s) during the consecutive test")
	poll := fs.Duration("poll", 250*time.Millisecond, "retry interval in the consecutive test")
	only := fs.String("only", "seq_replay,concurrent_dup,consecutive", "tests to run")
	_ = fs.Parse(args)
	if err := cm.finish("R1"); err != nil {
		return err
	}

	srv := bench.NewServer(*serverURL, bench.NewHTTPClient(30*time.Second, *conc+16))
	anvil, err := bench.DialAnvil(*anvilURL)
	if err != nil {
		return err
	}
	if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{Frozen: bench.BoolP(false), ReplayCheck: bench.BoolP(true)}); err != nil {
		return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
	}
	_ = anvil.SetIntervalMining(ctx, 0)
	if err := anvil.Mine(ctx, 10); err != nil {
		return err
	}
	if _, err := srv.Refresh(ctx); err != nil {
		return err
	}

	raw, err := bench.OpenRaw(cm.path("raw.csv"), r1Extra)
	if err != nil {
		return err
	}
	defer raw.Close()

	row := func(op string, trial, attempt int, acct string, height uint64, v bench.VerifyResult, verr error, extra map[string]any) {
		r := bench.Row{
			RunID: cm.runID, Rep: 1, Iter: trial, Op: op, Chain: cm.chain, Node: "anvil",
			Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
			Extra: map[string]any{"trial": trial, "attempt": attempt, "account_id": acct, "block_height": height},
		}
		if verr != nil {
			r.Outcome, r.Reason = bench.Reject, "error"
		}
		for k, val := range extra {
			r.Extra[k] = val
		}
		raw.Write(r)
	}

	// newCode mines a block, refreshes the server and signs tip−c.
	newCode := func(acct bench.Account) (uint64, string, error) {
		if err := anvil.Mine(ctx, 1); err != nil {
			return 0, "", err
		}
		if _, err := srv.Refresh(ctx); err != nil {
			return 0, "", err
		}
		tip, err := anvil.Tip(ctx)
		if err != nil {
			return 0, "", err
		}
		h := tip.Number.Uint64() - *c
		hash, err := anvil.HashAt(ctx, h)
		if err != nil {
			return 0, "", err
		}
		return h, acct.Code(hash), nil
	}

	tests := map[string]bool{}
	for _, t := range splitList(*only) {
		tests[t] = true
	}

	if tests["seq_replay"] {
		logf("seq_replay: %d trials", *trials)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			acct := bench.NewAccount(cm.master, "r1s")
			h, code, err := newCode(acct)
			if err != nil {
				return err
			}
			for a := 1; a <= 2; a++ {
				v, verr := srv.Verify(ctx, acct.ID, code)
				row("seq_replay", t, a, acct.ID, h, v, verr, nil)
			}
		}
	}

	if tests["concurrent_dup"] {
		logf("concurrent_dup: %d trials x %d concurrent requests", *trials, *conc)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			acct := bench.NewAccount(cm.master, "r1c")
			h, code, err := newCode(acct)
			if err != nil {
				return err
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			results := make([]bench.VerifyResult, *conc)
			errs := make([]error, *conc)
			for i := 0; i < *conc; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					results[i], errs[i] = srv.Verify(ctx, acct.ID, code)
				}(i)
			}
			close(start)
			wg.Wait()
			accepted := 0
			for i := range results {
				row("concurrent_dup", t, i+1, acct.ID, h, results[i], errs[i], nil)
				if results[i].Valid {
					accepted++
				}
			}
			if accepted != 1 {
				logf("  trial %d: %d accepted", t, accepted)
			}
		}
	}

	if tests["consecutive"] {
		logf("consecutive: %d trials, anvil block time %ds", *consTrials, *blockTime)
		if err := anvil.SetIntervalMining(ctx, *blockTime); err != nil {
			return fmt.Errorf("evm_setIntervalMining: %w", err)
		}
		defer anvil.SetIntervalMining(context.Background(), 0)

		signTip := func(acct bench.Account) (uint64, string, error) {
			tip, err := anvil.Tip(ctx)
			if err != nil {
				return 0, "", err
			}
			h := tip.Number.Uint64() - *c
			hash, err := anvil.HashAt(ctx, h)
			if err != nil {
				return 0, "", err
			}
			return h, acct.Code(hash), nil
		}
		extra := map[string]any{"block_time_s": *blockTime}
		for t := 1; t <= *consTrials && ctx.Err() == nil; t++ {
			acct := bench.NewAccount(cm.master, "r1q")
			attempt := 0
			// First login (retried only if something unexpected rejects it).
			var t0 time.Time
			var h1 uint64
			for ctx.Err() == nil {
				attempt++
				h, code, err := signTip(acct)
				if err != nil {
					return err
				}
				v, verr := srv.Verify(ctx, acct.ID, code)
				row("consecutive", t, attempt, acct.ID, h, v, verr, extra)
				if v.Valid {
					t0, h1 = time.Now(), h
					break
				}
				_ = sleepCtx(ctx, *poll)
			}
			// Second login: fresh code from the client's current tip until accepted.
			deadline := t0.Add(time.Duration(*blockTime*5) * time.Second)
			for ctx.Err() == nil && time.Now().Before(deadline) {
				_ = sleepCtx(ctx, *poll)
				attempt++
				h, code, err := signTip(acct)
				if err != nil {
					return err
				}
				v, verr := srv.Verify(ctx, acct.ID, code)
				e := map[string]any{"block_time_s": *blockTime}
				if v.Valid {
					e["wait_s"] = time.Since(t0).Seconds()
				}
				row("consecutive", t, attempt, acct.ID, h, v, verr, e)
				if v.Valid {
					logf("  trial %d: next login after %.1fs (block %d -> %d)", t, time.Since(t0).Seconds(), h1, h)
					break
				}
			}
		}
	}
	return raw.Flush()
}

func summarizeR1(dir string) error {
	rs, err := bench.ReadCSV(dir + "/raw.csv")
	if err != nil {
		return err
	}
	byTrial := func(op string) map[int][]bench.Record {
		m := map[int][]bench.Record{}
		for _, r := range rs {
			if r["op"] == op {
				m[r.I("trial")] = append(m[r.I("trial")], r)
			}
		}
		return m
	}

	t := bench.NewTable("Uji", "Percobaan", "Hasil", "Harapan", "Status")
	allOK := true
	var deviations []string

	// seq_replay
	seq := byTrial("seq_replay")
	firstOK, secondReplay := 0, 0
	for _, rows := range seq {
		for _, r := range rows {
			if r.I("attempt") == 1 && r["outcome"] == bench.Accept {
				firstOK++
			}
			if r.I("attempt") == 2 && r["outcome"] == bench.Reject && r["reason"] == "replay" {
				secondReplay++
			}
		}
	}
	n := len(seq)
	ok := n > 0 && firstOK == n && secondReplay == n
	allOK = allOK && ok
	if !ok {
		deviations = append(deviations, "kirim ulang berurutan")
	}
	t.Add("Kirim ulang berurutan", fmt.Sprint(n), "pertama diterima: "+bench.Ratio(firstOK, n), fmt.Sprintf("%d/%d", n, n), mark(ok))
	t.Add("", "", "kedua ditolak `replay`: "+bench.Ratio(secondReplay, n), fmt.Sprintf("%d/%d", n, n), "")

	// concurrent_dup
	conc := byTrial("concurrent_dup")
	dist := map[string]int{}
	exactlyOne := 0
	var bad []string
	var trialsSorted []int
	for tr := range conc {
		trialsSorted = append(trialsSorted, tr)
	}
	sort.Ints(trialsSorted)
	reqPerTrial := 0
	for _, tr := range trialsSorted {
		rows := conc[tr]
		reqPerTrial = len(rows)
		acc := bench.CountAccept(rows)
		switch {
		case acc == 0:
			dist["0"]++
		case acc == 1:
			dist["1"]++
			exactlyOne++
		default:
			dist["≥2"]++
			bad = append(bad, fmt.Sprintf("- trial %d: %d diterima, ts %s", tr, acc, rows[0]["ts"]))
		}
	}
	n = len(conc)
	ok = n > 0 && exactlyOne == n
	allOK = allOK && ok
	if !ok {
		deviations = append(deviations, "duplikat konkuren")
	}
	t.Add(fmt.Sprintf("Duplikat konkuren (%d permintaan/percobaan)", reqPerTrial), fmt.Sprint(n),
		"tepat satu diterima: "+bench.Ratio(exactlyOne, n), fmt.Sprintf("%d/%d", n, n), mark(ok))

	// consecutive
	cons := byTrial("consecutive")
	var waits []float64
	maxBlocks := 0
	blockTime := 0.0
	for _, rows := range cons {
		sort.Slice(rows, func(i, j int) bool { return rows[i].I("attempt") < rows[j].I("attempt") })
		var firstH int
		seenFirst := false
		for _, r := range rows {
			blockTime = r.F("block_time_s")
			if r["outcome"] != bench.Accept {
				continue
			}
			if !seenFirst {
				firstH, seenFirst = r.I("block_height"), true
				continue
			}
			waits = append(waits, r.F("wait_s"))
			if d := r.I("block_height") - firstH; d > maxBlocks {
				maxBlocks = d
			}
		}
	}
	n = len(cons)
	if n > 0 {
		ok = len(waits) == n && maxBlocks <= 1 && bench.Max(waits) <= blockTime+1
		allOK = allOK && ok
		if !ok {
			deviations = append(deviations, "login berturut-turut")
		}
		t.Add("Login sah berturut-turut", fmt.Sprint(n),
			fmt.Sprintf("tunggu median %s s (%s–%s), selisih blok maks: %d; selesai %d/%d",
				bench.S1(bench.Median(waits)), bench.S1(bench.Min(waits)), bench.S1(bench.Max(waits)), maxBlocks, len(waits), n),
			fmt.Sprintf("≤ 1 blok (%.0f s)", blockTime), mark(ok))
	}

	var rep bench.Report
	rep.Header(header(dir, "R1 — Replay dan atomisitas", rs, bench.EnvValue(dir, "Server http://wbotp-server:8080 w"), "3", verdict(allOK, strings.Join(deviations, ", "))))
	rep.Table(t)
	rep.P("Distribusi jumlah diterima per percobaan duplikat konkuren: `0: %d, 1: %d, ≥2: %d`.", dist["0"], dist["1"], dist["≥2"])
	latAll := bench.Floats(bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "seq_replay" }), "latency_ms")
	rep.P("Round trip kirim ulang berurutan (informasi): median %s ms, p95 %s ms.", bench.Ms(bench.Median(latAll)), bench.Ms(bench.Quantile(latAll, 0.95)))
	if len(bad) > 0 {
		if err := bench.UpsertAutoBlock(dir+"/notes.md", "R1-concurrent", "Percobaan duplikat konkuren dengan ≥2 diterima:\n"+strings.Join(bad, "\n")); err != nil {
			return err
		}
	}
	return rep.WriteFile(dir + "/summary.md")
}

func mark(ok bool) string {
	if ok {
		return "✓"
	}
	return "✗"
}

var _ = math.NaN
