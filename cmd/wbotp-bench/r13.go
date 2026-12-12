package main

import (
	"context"
	"flag"
	"fmt"
	mrand "math/rand/v2"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"andy-shi88/botp/internal/bench"
	"andy-shi88/botp/services"
)

// R13 — testbed baseline against TOTP and HOTP (review 7, M3), against anvil.
// The same server verifies all three schemes with the same per-account secret,
// HMAC-SHA-512, 6-digit truncation, consumed-state store and attempt limiter;
// only the moving factor differs.
//
//	client_skew  client clock shifted by s; server clock correct. TOTP codes
//	             are computed from the shifted clock; WB-OTP reads no clock.
//	server_skew  server clock shifted by o (admin clock hook, the same one as
//	             R10); client clock correct.
//	hotp         HOTP client counter k ahead of the server (k codes generated
//	             but not used), look-ahead L; then the next code after resync.
//	lifetime     how long a captured, unused code stays acceptable: TOTP and
//	             WB-OTP resubmitted every second with the replay check off (as
//	             R6); HOTP submitted once after a fixed age.
//
// Trials are spaced so that they fall at all phases of the 30-s TOTP step and
// the 12-s block interval; TOTP and WB-OTP trials are interleaved.
var r13Extra = []string{"part", "scheme", "skew_s", "server_offset_s", "trial", "account_id", "step_client",
	"tip_server", "offset", "desync_k", "lookahead", "t_since_gen_s", "code_id", "age_s", "block_height", "window"}

func runR13(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r13", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	serverURL := fs.String("server", "http://wbotp-server:8080", "auth server")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC")
	c := fs.Uint64("c", 3, "WB-OTP client offset c")
	blockTime := fs.Int("block-time", 12, "anvil interval mining (s)")
	parts := fs.String("parts", "client_skew,server_skew,hotp,lifetime", "parts to run")
	trials := fs.Int("trials", 100, "trials per (scheme, skew) and per HOTP desync")
	spacing := fs.Duration("spacing", 310*time.Millisecond, "time between trial starts (not a divisor of 30 s or 12 s)")
	clientSkews := fs.String("client-skews", "-150,-120,-90,-60,-45,-30,-15,0,15,30,45,60,90,120,150", "client clock offsets (s)")
	serverSkews := fs.String("server-skews", "-150,-90,-60,-30,-15,0,15,30,60,90,150", "server clock offsets (s)")
	step := fs.Duration("totp-step", 30*time.Second, "TOTP time step")
	window := fs.Int("totp-window", 1, "TOTP tolerance in steps on either side")
	desyncs := fs.String("hotp-desync", "0,1,5,9,10,11,20,50", "HOTP counter lead of the client")
	look := fs.Int("hotp-lookahead", 10, "HOTP look-ahead L")
	lifeCodes := fs.Int("life-codes", 20, "codes per scheme in the lifetime part")
	lifeMax := fs.Duration("life-max", 10*time.Minute, "stop resubmitting a code after this")
	hotpAge := fs.Duration("hotp-age", 5*time.Minute, "age at which an unused HOTP code is submitted")
	maxSkew := fs.Duration("max-clock-skew", 15*time.Second, "WB-OTP future-timestamp check (epsilon)")
	lmax := fs.Duration("lmax", 120*time.Second, "WB-OTP L_max")
	_ = fs.Parse(args)
	if err := cm.finish("R13"); err != nil {
		return err
	}
	srv := bench.NewServer(*serverURL, nil)
	anvil, err := bench.DialAnvil(*anvilURL)
	if err != nil {
		return err
	}
	raw, err := bench.OpenRaw(cm.path("raw.csv"), r13Extra)
	if err != nil {
		return err
	}
	defer raw.Close()
	off := bench.Limit{}
	base := bench.RuntimeConfig{Window: bench.IntP(7), Frozen: bench.BoolP(false), ReplayCheck: bench.BoolP(true),
		ClockOffsetMs: bench.Int64P(0), MaxBlockAgeMs: bench.Int64P(lmax.Milliseconds()),
		MaxClockSkewMs: bench.Int64P(maxSkew.Milliseconds()), Limiter: &off,
		TOTPStepMs: bench.Int64P(step.Milliseconds()), TOTPWindow: bench.IntP(*window), HOTPLookahead: bench.IntP(*look)}
	if _, err := srv.SetConfig(ctx, base); err != nil {
		return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
	}
	defer srv.SetConfig(context.Background(), bench.RuntimeConfig{ClockOffsetMs: bench.Int64P(0), ReplayCheck: bench.BoolP(true)})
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

	// wbotpCode signs the block c below anvil's tip.
	wbotpCode := func(acct bench.Account) (uint64, string, error) {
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
	// trial runs one authentication with the client clock at now+clientSkew.
	trial := func(part, scheme string, clientSkew, serverOff time.Duration, n int) {
		acct := bench.NewAccount(cm.master, "r13"+scheme)
		extra := map[string]any{"part": part, "scheme": scheme, "skew_s": clientSkew.Seconds(),
			"server_offset_s": serverOff.Seconds(), "trial": n, "account_id": acct.ID}
		var code string
		switch scheme {
		case "totp":
			ct := time.Now().Add(clientSkew)
			extra["step_client"] = services.TOTPStep(ct, *step)
			code = services.TOTPCodeAt(ct, *step, acct.Secret)
		case "wbotp":
			h, cd, err := wbotpCode(acct)
			if err != nil {
				raw.Write(bench.Row{RunID: cm.runID, Rep: 1, Iter: n, Op: part, Chain: cm.chain, Node: "anvil",
					Outcome: bench.Fail, Reason: "client_error", TS: time.Now(), Extra: extra})
				return
			}
			extra["block_height"] = h
			code = cd
		}
		v, verr := srv.VerifyAs(ctx, scheme, acct.ID, code, "")
		row := bench.Row{RunID: cm.runID, Rep: 1, Iter: n, Op: part, Chain: cm.chain, Node: "anvil",
			Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent, Extra: extra}
		extra["tip_server"], extra["offset"], extra["window"] = v.Tip, v.Offset, v.Window
		if verr != nil {
			row.Outcome, row.Reason = bench.Reject, "error"
		}
		raw.Write(row)
	}
	// sweep runs trials for every (scheme, skew), interleaved in random order.
	sweep := func(part string, skews []int, server bool) error {
		type job struct {
			scheme string
			skew   int
			n      int
		}
		var jobs []job
		for _, s := range skews {
			for _, sc := range []string{"totp", "wbotp"} {
				for n := 1; n <= *trials; n++ {
					jobs = append(jobs, job{sc, s, n})
				}
			}
		}
		if server {
			// Server offsets cannot be interleaved (one server clock), so the
			// order is randomised within each offset.
			sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].skew < jobs[j].skew })
			for lo := 0; lo < len(jobs); {
				hi := lo
				for hi < len(jobs) && jobs[hi].skew == jobs[lo].skew {
					hi++
				}
				mrand.Shuffle(hi-lo, func(i, j int) { jobs[lo+i], jobs[lo+j] = jobs[lo+j], jobs[lo+i] })
				lo = hi
			}
		} else {
			mrand.Shuffle(len(jobs), func(i, j int) { jobs[i], jobs[j] = jobs[j], jobs[i] })
		}
		logf("%s: %d trials, ~%s", part, len(jobs), (time.Duration(len(jobs)) * *spacing).Round(time.Second))
		cur := 1 << 30
		for i, j := range jobs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cs, so := time.Duration(j.skew)*time.Second, time.Duration(0)
			if server {
				cs, so = 0, time.Duration(j.skew)*time.Second
				if j.skew != cur {
					if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ClockOffsetMs: bench.Int64P(so.Milliseconds())}); err != nil {
						return err
					}
					cur = j.skew
					logf("  server clock offset %+ds", j.skew)
				}
			}
			t0 := time.Now()
			trial(part, j.scheme, cs, so, j.n)
			if (i+1)%500 == 0 {
				logf("  %d/%d", i+1, len(jobs))
				_ = raw.Flush()
			}
			_ = sleepCtx(ctx, *spacing-time.Since(t0))
		}
		_, err := srv.SetConfig(ctx, bench.RuntimeConfig{ClockOffsetMs: bench.Int64P(0)})
		return err
	}

	if want["client_skew"] {
		ss, err := parseInts(*clientSkews)
		if err != nil {
			return err
		}
		if err := sweep("client_skew", ss, false); err != nil {
			return err
		}
	}
	if want["server_skew"] {
		ss, err := parseInts(*serverSkews)
		if err != nil {
			return err
		}
		if err := sweep("server_skew", ss, true); err != nil {
			return err
		}
	}
	if want["hotp"] {
		ks, err := parseInts(*desyncs)
		if err != nil {
			return err
		}
		logf("hotp: desync %v, look-ahead %d, %d trials each", ks, *look, *trials)
		for _, k := range ks {
			for n := 1; n <= *trials && ctx.Err() == nil; n++ {
				acct := bench.NewAccount(cm.master, "r13hotp")
				for i, ctr := range []uint64{uint64(k), uint64(k) + 1} {
					op := "hotp"
					if i == 1 {
						op = "hotp_next" // the next code after the (re)synchronizing accept
					}
					v, verr := srv.VerifyAs(ctx, "hotp", acct.ID, services.CounterCode(ctr, acct.Secret), "")
					row := bench.Row{RunID: cm.runID, Rep: 1, Iter: n, Op: op, Chain: cm.chain, Node: "-",
						Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
						Extra: map[string]any{"part": "hotp", "scheme": "hotp", "desync_k": k, "lookahead": *look,
							"trial": n, "account_id": acct.ID, "tip_server": v.Tip, "offset": v.Offset}}
					if verr != nil {
						row.Outcome, row.Reason = bench.Reject, "error"
					}
					raw.Write(row)
					if !v.Valid {
						break // no resync, so the next code says nothing new
					}
				}
			}
		}
		_ = raw.Flush()
	}
	if want["lifetime"] {
		if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ReplayCheck: bench.BoolP(false)}); err != nil {
			return err
		}
		logf("lifetime: %d codes per scheme, replay check off; HOTP submitted after %s", *lifeCodes, *hotpAge)
		var mu sync.Mutex
		write := func(r bench.Row) { mu.Lock(); raw.Write(r); mu.Unlock() }
		var wg sync.WaitGroup
		for _, sc := range []string{"totp", "wbotp"} {
			for id := 1; id <= *lifeCodes; id++ {
				wg.Add(1)
				go func(sc string, id int) {
					defer wg.Done()
					// Spread the codes over one TOTP step / several blocks.
					_ = sleepCtx(ctx, time.Duration(id)*(*step)/time.Duration(*lifeCodes))
					acct := bench.NewAccount(cm.master, "r13life"+sc)
					var code string
					var h uint64
					gen := time.Now()
					if sc == "totp" {
						code = services.TOTPCodeAt(gen, *step, acct.Secret)
					} else {
						var err error
						if h, code, err = wbotpCode(acct); err != nil {
							return
						}
					}
					for k := 1; ctx.Err() == nil; k++ {
						v, verr := srv.VerifyAs(ctx, sc, acct.ID, code, "")
						r := bench.Row{RunID: cm.runID, Rep: 1, Iter: k, Op: "resend", Chain: cm.chain, Node: "anvil",
							Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
							Extra: map[string]any{"part": "lifetime", "scheme": sc, "code_id": id, "account_id": acct.ID,
								"t_since_gen_s": v.Sent.Sub(gen).Seconds(), "block_height": h, "tip_server": v.Tip}}
						if verr != nil {
							r.Outcome, r.Reason = bench.Reject, "error"
						}
						write(r)
						if !v.Valid || time.Since(gen) > *lifeMax {
							return
						}
						_ = sleepCtx(ctx, time.Second-time.Since(v.Sent))
					}
				}(sc, id)
			}
		}
		for id := 1; id <= *lifeCodes; id++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				acct := bench.NewAccount(cm.master, "r13lifehotp")
				code := services.CounterCode(0, acct.Secret)
				gen := time.Now()
				if sleepCtx(ctx, *hotpAge) != nil {
					return
				}
				v, verr := srv.VerifyAs(ctx, "hotp", acct.ID, code, "")
				r := bench.Row{RunID: cm.runID, Rep: 1, Iter: 1, Op: "hotp_age", Chain: cm.chain, Node: "-",
					Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
					Extra: map[string]any{"part": "lifetime", "scheme": "hotp", "code_id": id, "account_id": acct.ID,
						"age_s": v.Sent.Sub(gen).Seconds()}}
				if verr != nil {
					r.Outcome, r.Reason = bench.Reject, "error"
				}
				write(r)
			}(id)
		}
		wg.Wait()
		if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ReplayCheck: bench.BoolP(true)}); err != nil {
			return err
		}
	}
	return raw.Flush()
}

func summarizeR13(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	label := map[string]string{"totp": "TOTP (±1 step)", "wbotp": "WB-OTP (w=7, c=3)", "hotp": "HOTP"}
	var rep bench.Report
	rep.Header(header(dir, "R13 — Testbed baseline: TOTP and HOTP", rs, "7 (WB-OTP)", "3 (WB-OTP)",
		"see tables: acceptance under client and server clock skew, HOTP desync, captured-code lifetime"))
	rep.P("All schemes are verified by the same server with the same secret, HMAC-SHA-512 and 6-digit truncation; only the moving factor differs. Wilson 95%% intervals.")

	skewTable := func(part, col, title string) error {
		g := bench.Filter(rs, func(r bench.Record) bool { return r["op"] == part })
		if len(g) == 0 {
			return nil
		}
		type key struct {
			scheme string
			s      int
		}
		groups := map[key][]bench.Record{}
		set := map[int]bool{}
		for _, r := range g {
			k := key{r["scheme"], int(r.F(col))}
			groups[k] = append(groups[k], r)
			set[k.s] = true
		}
		t := bench.NewTable("Offset (s)", label["totp"], "TOTP rejects", label["wbotp"], "WB-OTP rejects")
		chart := bench.Chart{Title: title, XLabel: "offset (s)", YLabel: "accepted (%)", Lines: true,
			YMin: ptr(0.0), YMax: ptr(100.0)}
		series := map[string]*bench.Series{"totp": {Name: label["totp"]}, "wbotp": {Name: label["wbotp"]}}
		for _, s := range sortedKeys(set) {
			cells := []string{fmt.Sprint(s)}
			for _, sc := range []string{"totp", "wbotp"} {
				x := groups[key{sc, s}]
				acc := bench.CountAccept(x)
				rej := bench.Filter(x, func(r bench.Record) bool { return r["outcome"] != bench.Accept })
				cells = append(cells, bench.Ratio(acc, len(x)), countBy(rej, "reason"))
				if len(x) > 0 {
					lo, hi := bench.Wilson(acc, len(x))
					series[sc].Points = append(series[sc].Points, bench.Point{X: float64(s),
						Y: 100 * float64(acc) / float64(len(x)), Lo: 100 * lo, Hi: 100 * hi})
				}
			}
			t.Add(cells...)
		}
		chart.Series = []bench.Series{*series["totp"], *series["wbotp"]}
		rep.H2(title)
		rep.Table(t)
		return chart.WriteSVG(filepath.Join(dir, part+".svg"))
	}
	if err := skewTable("client_skew", "skew_s", "Client clock skew"); err != nil {
		return err
	}
	rep.P("TOTP with ±1 step accepts every code for |s| < 30 s, about 1 − (|s| − 30)/30 for 30 ≤ |s| < 60 s, and none beyond; WB-OTP reads no client clock.")
	if err := skewTable("server_skew", "server_offset_s", "Server clock skew"); err != nil {
		return err
	}
	rep.P("For WB-OTP, a server clock behind by more than ε plus the age of the newest block is refused as `clock_skew`, and one ahead by more than L_max minus the block age as `stale_chain`/`expired` (as R10).")

	hs := bench.Filter(rs, func(r bench.Record) bool { return r["op"] == "hotp" || r["op"] == "hotp_next" })
	if len(hs) > 0 {
		kset := map[int]bool{}
		for _, r := range hs {
			kset[r.I("desync_k")] = true
		}
		t := bench.NewTable("Client lead k", "Look-ahead", "Accepted [95% CI]", "Rejects", "Next code after resync")
		for _, k := range sortedKeys(kset) {
			a := bench.Filter(hs, func(r bench.Record) bool { return r.I("desync_k") == k && r["op"] == "hotp" })
			nx := bench.Filter(hs, func(r bench.Record) bool { return r.I("desync_k") == k && r["op"] == "hotp_next" })
			rej := bench.Filter(a, func(r bench.Record) bool { return r["outcome"] != bench.Accept })
			la := "?"
			if len(a) > 0 {
				la = a[0]["lookahead"]
			}
			t.Add(fmt.Sprint(k), la, bench.Ratio(bench.CountAccept(a), len(a)), countBy(rej, "reason"),
				bench.Ratio(bench.CountAccept(nx), len(nx)))
		}
		rep.H2("HOTP counter desynchronization")
		rep.Table(t)
	}

	ls := bench.Filter(rs, func(r bench.Record) bool { return r["part"] == "lifetime" })
	if len(ls) > 0 {
		t := bench.NewTable("Scheme", "Codes", "Lifetime median (s)", "Range (s)", "Ended by")
		for _, sc := range []string{"totp", "wbotp"} {
			g := bench.Filter(ls, func(r bench.Record) bool { return r["scheme"] == sc && r["op"] == "resend" })
			byCode := map[string][]bench.Record{}
			for _, r := range g {
				byCode[r["code_id"]] = append(byCode[r["code_id"]], r)
			}
			var life []float64
			var ends []bench.Record
			for _, rr := range byCode {
				sort.Slice(rr, func(i, j int) bool { return rr[i].I("iter") < rr[j].I("iter") })
				lastOK := 0.0
				for _, r := range rr {
					if r["outcome"] == bench.Accept {
						lastOK = r.F("t_since_gen_s")
					} else {
						ends = append(ends, r)
						break
					}
				}
				life = append(life, lastOK)
			}
			if len(life) == 0 {
				continue
			}
			t.Add(label[sc], fmt.Sprint(len(life)), bench.S1(bench.Median(life)),
				bench.S1(bench.Min(life))+"–"+bench.S1(bench.Max(life)), countBy(ends, "reason"))
		}
		ha := bench.Filter(ls, func(r bench.Record) bool { return r["op"] == "hotp_age" })
		if len(ha) > 0 {
			ages := bench.Floats(ha, "age_s")
			t.Add(label["hotp"], fmt.Sprint(len(ha)), fmt.Sprintf("≥ %s (still valid)", bench.S1(bench.Min(ages))),
				"–", fmt.Sprintf("%s accepted after %s s unused", bench.Ratio(bench.CountAccept(ha), len(ha)), bench.S1(bench.Median(ages))))
		}
		rep.H2("Lifetime of a captured, unused code")
		rep.P("TOTP and WB-OTP: resubmitted every second with the replay check off until rejected (WB-OTP as R6, here on anvil). HOTP: an unused code stays valid until a later code is used, so it is submitted once after a fixed age.")
		rep.Table(t)
	}
	rep.P("Figures: `client_skew.svg`, `server_skew.svg`.")
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}

var _ = strings.Join
