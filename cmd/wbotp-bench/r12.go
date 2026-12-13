package main

import (
	"context"
	"flag"
	"fmt"
	mrand "math/rand/v2"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R12 — online guessing and the attempt limit (review 7, M1), against anvil.
//
//	nolimit  attempt limit off: random codes for one account at full rate;
//	         measures the guessing rate and counts actual forgeries
//	limit    attempt limit on (LimitAccount per period): the same attack,
//	         rotating over many client IDs (the attacker's best case), so only
//	         the account limit binds; counts compared attempts per period
//	dos      attempt limit on (account and client limits): k attackers with
//	         distinct client IDs send wrong codes while the legitimate user
//	         logs in once per block; measures whether the user is locked out
//
// The brute-force parts write one row per second (op=bucket) and one per
// accepted guess (op=forgery); the dos part one row per user login
// (op=victim) and one per attacker second (op=attacker_bucket).
var r12Extra = []string{"part", "sec", "attempts", "compared", "locked", "accepts", "errors",
	"limit_account", "limit_client", "period_s", "attackers", "block_height", "account_id", "client", "retry_after_ms", "workers"}

func runR12(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r12", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	serverURL := fs.String("server", "http://wbotp-server:8080", "auth server (TRUST_CLIENT_HEADER=1)")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC")
	c := fs.Uint64("c", 3, "client offset c (legitimate user)")
	blockTime := fs.Int("block-time", 12, "anvil interval mining (s)")
	parts := fs.String("parts", "nolimit,limit,dos", "parts to run")
	workers := fs.Int("workers", 64, "concurrent guessing goroutines")
	noLimitDur := fs.Duration("nolimit-duration", 2*time.Minute, "duration of the unlimited brute force")
	limitAcct := fs.Int("limit-account", 10, "attempt limit per account and period")
	limitCli := fs.Int("limit-client", 5, "attempt limit per (account, client) and period (dos part)")
	period := fs.Duration("period", time.Minute, "limiter period (shortened from the 15-min default so a run covers several periods)")
	periods := fs.Int("periods", 5, "periods of the limited brute force")
	bfClients := fs.Int("bf-clients", 1000, "client IDs the limited brute force rotates over")
	attackers := fs.String("dos-attackers", "0,1,2,4", "numbers of attacking clients in the dos part")
	dosDur := fs.Duration("dos-duration", 2*time.Minute, "duration per dos condition")
	dosGap := fs.Duration("dos-gap", 200*time.Millisecond, "pause between one attacker's attempts")
	_ = fs.Parse(args)
	if err := cm.finish("R12"); err != nil {
		return err
	}
	srv := bench.NewServer(*serverURL, bench.NewHTTPClient(15*time.Second, *workers+16))
	anvil, err := bench.DialAnvil(*anvilURL)
	if err != nil {
		return err
	}
	raw, err := bench.OpenRaw(cm.path("raw.csv"), r12Extra)
	if err != nil {
		return err
	}
	defer raw.Close()
	off := bench.Limit{}
	defer srv.SetConfig(context.Background(), bench.RuntimeConfig{Limiter: &off})

	if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{Window: bench.IntP(7), Frozen: bench.BoolP(false),
		ReplayCheck: bench.BoolP(true), Limiter: &off}); err != nil {
		return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
	}
	if st, err := srv.Status(ctx); err == nil && st["trust_client_header"] != true {
		return fmt.Errorf("server must run with TRUST_CLIENT_HEADER=1 (the experiment names its clients)")
	}
	if err := anvil.SetIntervalMining(ctx, *blockTime); err != nil {
		return err
	}
	if _, err := srv.WaitReady(ctx, 7, 5*time.Minute); err != nil {
		return err
	}
	if err := srv.WaitPastFloor(ctx, *c, 5*time.Minute); err != nil {
		return err
	}

	want := map[string]bool{}
	for _, p := range splitList(*parts) {
		want[p] = true
	}

	// bruteForce guesses random codes for one account for d and writes the
	// per-second buckets. client(i) names the client of the i-th attempt.
	bruteForce := func(part string, d time.Duration, lim bench.Limit, client func(i int64) string) error {
		if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{Limiter: &lim}); err != nil {
			return err
		}
		acct := bench.NewAccount(cm.master, "r12"+part)
		type bucket struct{ attempts, compared, locked, accepts, errors atomic.Int64 }
		n := int(d/time.Second) + 2
		buckets := make([]bucket, n)
		start := time.Now()
		var seq atomic.Int64
		var mu sync.Mutex
		var forgeries []bench.Row
		runCtx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		var wg sync.WaitGroup
		for wk := 0; wk < *workers; wk++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for runCtx.Err() == nil {
					i := seq.Add(1)
					code := fmt.Sprintf("%06d", mrand.IntN(1_000_000))
					cli := client(i)
					v, verr := srv.VerifyAs(runCtx, "wbotp", acct.ID, code, cli)
					if runCtx.Err() != nil {
						return
					}
					sec := min(int(time.Since(start)/time.Second), n-1)
					b := &buckets[sec]
					b.attempts.Add(1)
					switch {
					case verr != nil || v.Reason == "error":
						b.errors.Add(1)
					case v.Reason == "locked":
						b.locked.Add(1)
					case v.Valid:
						b.compared.Add(1)
						b.accepts.Add(1)
						mu.Lock()
						forgeries = append(forgeries, bench.Row{RunID: cm.runID, Rep: 1, Iter: int(i), Op: "forgery",
							Chain: cm.chain, Node: "anvil", Outcome: bench.Accept, LatencyMs: v.RoundTripMs, TS: v.Sent,
							Extra: map[string]any{"part": part, "sec": sec, "block_height": v.Height, "account_id": acct.ID,
								"client": cli, "limit_account": lim.LimitAccount, "limit_client": lim.LimitClient,
								"period_s": float64(lim.PeriodMs) / 1000, "workers": *workers}})
						mu.Unlock()
					default:
						// no_match, replay, expired, below_floor: the code was compared.
						b.compared.Add(1)
					}
				}
			}()
		}
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
	wait:
		for {
			select {
			case <-runCtx.Done():
				break wait
			case <-ticker.C:
				var a, f int64
				for i := range buckets {
					a += buckets[i].attempts.Load()
					f += buckets[i].accepts.Load()
				}
				logf("  [%s] %s: %d attempts, %d forgeries", part, time.Since(start).Round(time.Second), a, f)
			}
		}
		wg.Wait()
		for sec := range buckets {
			b := &buckets[sec]
			if b.attempts.Load() == 0 {
				continue
			}
			raw.Write(bench.Row{RunID: cm.runID, Rep: 1, Iter: sec, Op: "bucket", Chain: cm.chain, Node: "anvil",
				TS: start.Add(time.Duration(sec) * time.Second),
				Extra: map[string]any{"part": part, "sec": sec, "attempts": b.attempts.Load(), "compared": b.compared.Load(),
					"locked": b.locked.Load(), "accepts": b.accepts.Load(), "errors": b.errors.Load(),
					"limit_account": lim.LimitAccount, "limit_client": lim.LimitClient,
					"period_s": float64(lim.PeriodMs) / 1000, "account_id": acct.ID, "workers": *workers}})
		}
		for _, r := range forgeries {
			raw.Write(r)
		}
		return raw.Flush()
	}

	if want["nolimit"] {
		logf("nolimit: %d workers, %s, attempt limit off", *workers, *noLimitDur)
		if err := bruteForce("nolimit", *noLimitDur, off, func(int64) string { return "attacker" }); err != nil {
			return err
		}
	}
	if want["limit"] {
		lim := bench.Limit{LimitAccount: *limitAcct, PeriodMs: period.Milliseconds()}
		logf("limit: %d workers, %d x %s, account limit %d, %d rotating clients", *workers, *periods, *period, *limitAcct, *bfClients)
		if err := bruteForce("limit", time.Duration(*periods)**period, lim,
			func(i int64) string { return "attacker-" + strconv.FormatInt(i%int64(*bfClients), 10) }); err != nil {
			return err
		}
	}

	if want["dos"] {
		ks, err := parseInts(*attackers)
		if err != nil {
			return err
		}
		lim := bench.Limit{LimitAccount: *limitAcct, LimitClient: *limitCli, PeriodMs: period.Milliseconds()}
		if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{Limiter: &lim}); err != nil {
			return err
		}
		for _, k := range ks {
			logf("dos: %d attackers, account limit %d, client limit %d, period %s", k, *limitAcct, *limitCli, *period)
			victim := bench.NewAccount(cm.master, "r12victim")
			runCtx, cancel := context.WithTimeout(ctx, *dosDur)
			var wg sync.WaitGroup
			for a := 0; a < k; a++ {
				wg.Add(1)
				go func(a int) {
					defer wg.Done()
					cli := fmt.Sprintf("attacker-%d", a)
					start := time.Now()
					counts := map[int][3]int64{} // sec -> attempts, compared, locked
					for runCtx.Err() == nil {
						v, verr := srv.VerifyAs(runCtx, "wbotp", victim.ID, fmt.Sprintf("%06d", mrand.IntN(1_000_000)), cli)
						if runCtx.Err() != nil {
							break
						}
						sec := int(time.Since(start) / time.Second)
						x := counts[sec]
						x[0]++
						if verr == nil && v.Reason == "locked" {
							x[2]++
						} else if verr == nil && v.Reason != "error" {
							x[1]++
						}
						counts[sec] = x
						_ = sleepCtx(runCtx, *dosGap)
					}
					for sec, x := range counts {
						raw.Write(bench.Row{RunID: cm.runID, Rep: 1, Iter: sec, Op: "attacker_bucket", Chain: cm.chain, Node: "anvil",
							TS: start.Add(time.Duration(sec) * time.Second),
							Extra: map[string]any{"part": "dos", "sec": sec, "attempts": x[0], "compared": x[1], "locked": x[2],
								"attackers": k, "client": cli, "account_id": victim.ID, "limit_account": *limitAcct,
								"limit_client": *limitCli, "period_s": period.Seconds()}})
					}
				}(a)
			}
			// The user logs in once per block with a valid code.
			start := time.Now()
			iter := 0
			for runCtx.Err() == nil {
				t0 := time.Now()
				iter++
				tip, err := anvil.Tip(runCtx)
				if err != nil {
					break
				}
				h := tip.Number.Uint64() - *c
				hash, err := anvil.HashAt(runCtx, h)
				if err != nil {
					break
				}
				v, verr := srv.VerifyAs(runCtx, "wbotp", victim.ID, victim.Code(hash), "user")
				if runCtx.Err() != nil {
					break
				}
				row := bench.Row{RunID: cm.runID, Rep: 1, Iter: iter, Op: "victim", Chain: cm.chain, Node: "anvil",
					Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
					Extra: map[string]any{"part": "dos", "sec": int(time.Since(start) / time.Second), "attackers": k,
						"block_height": h, "account_id": victim.ID, "client": "user", "retry_after_ms": v.RetryAfterMs,
						"limit_account": *limitAcct, "limit_client": *limitCli, "period_s": period.Seconds()}}
				if verr != nil {
					row.Outcome, row.Reason = bench.Reject, "error"
				}
				raw.Write(row)
				_ = sleepCtx(runCtx, time.Duration(*blockTime)*time.Second-time.Since(t0))
			}
			cancel()
			wg.Wait()
			_ = raw.Flush()
		}
	}
	return raw.Flush()
}

func summarizeR12(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	const pAttempt = 7 * (1e-6 + 1.0/(1<<31)) // w(10^-d + 2^-31), w=7, d=6
	var rep bench.Report
	ok := true
	var notes []string

	t := bench.NewTable("Part", "Limit (acct/client, period)", "Duration (s)", "Attempts", "Rate (req/s)",
		"Compared", "Locked", "Forgeries", "Bound (compared × p)", "Max compared per period")
	for _, part := range []string{"nolimit", "limit"} {
		bs := bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "bucket" && r["part"] == part })
		if len(bs) == 0 {
			continue
		}
		sort.Slice(bs, func(i, j int) bool { return bs[i].I("sec") < bs[j].I("sec") })
		var att, cmp, lck, acc float64
		for _, b := range bs {
			att += b.F("attempts")
			cmp += b.F("compared")
			lck += b.F("locked")
			acc += b.F("accepts")
		}
		dur := float64(bs[len(bs)-1].I("sec") + 1)
		limA := bs[0].I("limit_account")
		per := bs[0].F("period_s")
		maxPer := "–"
		if per > 0 {
			// Fixed windows from the first compared attempt, as the server's.
			first := -1
			for _, b := range bs {
				if b.F("compared") > 0 {
					first = b.I("sec")
					break
				}
			}
			win := map[int]float64{}
			for _, b := range bs {
				if first >= 0 && b.I("sec") >= first {
					win[(b.I("sec")-first)/int(per)] += b.F("compared")
				}
			}
			m := 0.0
			for _, v := range win {
				m = max(m, v)
			}
			maxPer = fmt.Sprintf("%.0f (limit %d)", m, limA)
			// One-second buckets can straddle a window edge by up to a second.
			if m > float64(limA) {
				ok = false
				notes = append(notes, fmt.Sprintf("%s: %.0f compared in one period > limit %d", part, m, limA))
			}
		}
		limStr := "off"
		if limA > 0 {
			limStr = fmt.Sprintf("%d/%s, %.0f s", limA, orDash(bs[0]["limit_client"]), per)
		}
		t.Add(part, limStr, fmt.Sprintf("%.0f", dur), fmt.Sprintf("%.0f", att), fmt.Sprintf("%.0f", att/dur),
			fmt.Sprintf("%.0f", cmp), fmt.Sprintf("%.0f", lck), fmt.Sprintf("%.0f", acc),
			fmt.Sprintf("%.2f", cmp*pAttempt), maxPer)
	}

	vt := bench.NewTable("Attackers", "User logins", "Accepted [95% CI]", "Rejects", "Attacker attempts", "Attacker compared")
	vs := bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "victim" })
	as := bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "attacker_bucket" })
	kset := map[int]bool{}
	for _, r := range vs {
		kset[r.I("attackers")] = true
	}
	limA, limC := "?", "?"
	if len(vs) > 0 {
		limA, limC = vs[0]["limit_account"], vs[0]["limit_client"]
	}
	for _, k := range sortedKeys(kset) {
		g := bench.Filter(vs, func(r bench.Record) bool { return r.I("attackers") == k })
		ag := bench.Filter(as, func(r bench.Record) bool { return r.I("attackers") == k })
		var aa, ac float64
		for _, r := range ag {
			aa += r.F("attempts")
			ac += r.F("compared")
		}
		rej := bench.Filter(g, func(r bench.Record) bool { return r["outcome"] != bench.Accept })
		vt.Add(fmt.Sprint(k), fmt.Sprint(len(g)), bench.Ratio(bench.CountAccept(g), len(g)), countBy(rej, "reason"),
			fmt.Sprintf("%.0f", aa), fmt.Sprintf("%.0f", ac))
	}

	concl := "attempt limit bounds the compared attempts per period; see tables"
	if !ok {
		concl = "deviation: " + fmt.Sprint(notes)
	}
	rep.Header(header(dir, "R12 — Online guessing and the attempt limit", rs, "7", "3", verdict(ok, concl)))
	rep.P("Bound = compared attempts × w(10^-d + 2^-31) = compared × %.2e (w = 7, d = 6), the bound of Theorem 1; it is an upper bound, not an expectation. After a forgery at height h, every candidate at or below h is consumed (a compared attempt that can only be a replay), so an attacker faces about one fresh block per slot and forges at most about one code per block; the observed count is therefore well below the bound. A compared attempt is one that reached the code comparison (accepted, no_match, replay, expired, below_floor); locked attempts are not compared. The limited part rotates over many client IDs, so only the account limit binds. `Max compared per period` counts per fixed window from the first compared attempt, as the server does.", pAttempt)
	rep.Table(t)
	rep.H2("Denial of service against the user")
	rep.P("Account limit %s, client limit %s per period. The user logs in once per block from its own client; each attacker sends wrong codes from a distinct client. With k × client limit ≥ account limit, the attackers lock the account for everybody until the period ends.", limA, limC)
	rep.Table(vt)
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}

func orDash(s string) string {
	if s == "" || s == "0" {
		return "–"
	}
	return s
}
