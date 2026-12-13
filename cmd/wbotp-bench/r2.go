package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R2 — verification paths, cache refresh and the Helios data path.
//
// Part A (anvil server): every iteration measures the accept, reject (wrong
// code: all w candidates checked) and replay paths, each with a fresh account
// so the consumed-state does not reject the benchmark itself.
//
// Part B (light-node server): POST /cache back-to-back and with a real 12 s
// gap, with the server's poller frozen so the measured refresh is the only one.
// The rpcproxy logs in front of Helios are copied into proxy.csv so the
// summary can tell whether a refresh reaches the execution RPC.
var r2Extra = []string{"path", "handler_ms", "roundtrip_ms", "account_id", "warmup"}

var refreshCols = []string{"run_id", "rep", "iter", "mode", "latency_ms", "roundtrip_ms", "n_hashes", "attempts", "parent_mismatches", "ts_start", "ts_end", "warmup", "error"}

func runR2(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r2", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	serverURL := fs.String("server", "http://wbotp-server:8080", "auth server on anvil (verify paths)")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC (blocks are mined so the cache holds w blocks)")
	lightURL := fs.String("light-server", "http://wbotp-server-light:8080", "auth server on Helios (cache refresh)")
	lightChain := fs.String("light-chain", "mainnet", "chain of the Helios node")
	c := fs.Uint64("c", 3, "client offset c")
	iterations := fs.Int("iterations", 110, "iterations per repetition (incl. warm-up)")
	warmup := fs.Int("warmup", 10, "warm-up iterations per repetition")
	reps := fs.Int("repetitions", 10, "repetitions")
	cooldown := fs.Duration("cooldown", 30*time.Second, "pause between repetitions")
	modes := fs.String("refresh-modes", "back-to-back,gap12", "cache refresh modes")
	gap := fs.Duration("gap", 12*time.Second, "gap between refreshes in gap mode")
	gapReps := fs.Int("gap-repetitions", 3, "repetitions in gap mode (each takes iterations × gap)")
	proxyLogs := fs.String("proxy-logs", "/proxylogs", "directory with rpcproxy CSV logs (exec.csv, cons.csv)")
	only := fs.String("only", "verify,refresh", "parts to run")
	cpuNames := fs.String("cpu-containers", "wbotp-server,wbotp-bench,wbotp-server-light,wbotp-helios,wbotp-exec-proxy,wbotp-cons-proxy",
		"containers whose CPU is measured per phase via the docker socket (missing ones are skipped)")
	_ = fs.Parse(args)
	if err := cm.finish("R2"); err != nil {
		return err
	}
	parts := map[string]bool{}
	for _, p := range splitList(*only) {
		parts[p] = true
	}

	phases, err := bench.OpenPhases(cm.path("phases.csv"))
	if err != nil {
		return err
	}
	defer phases.Close()
	meter, err := bench.NewCPUMeter(cm.path("cpu_phase.csv"), splitList(*cpuNames))
	if err != nil {
		return err
	}
	defer meter.Close()
	runStart := time.Now()

	if parts["verify"] {
		anvil, err := bench.DialAnvil(*anvilURL)
		if err != nil {
			return err
		}
		if err := anvil.Mine(ctx, 10); err != nil {
			return fmt.Errorf("anvil_mine: %w", err)
		}
		if _, err := bench.NewServer(*serverURL, nil).Refresh(ctx); err != nil {
			return err
		}
		if err := r2Verify(ctx, &cm, *serverURL, *c, *iterations, *warmup, *reps, *cooldown, phases, meter); err != nil {
			return err
		}
	}
	if parts["refresh"] {
		light := bench.NewServer(*lightURL, nil)
		if _, err := light.WaitReady(ctx, 1, 10*time.Minute); err != nil {
			return err
		}
		if err := r2Refresh(ctx, &cm, light, *lightChain, splitList(*modes), *iterations, *warmup, *reps, *gapReps, *gap, *cooldown, phases, meter); err != nil {
			return err
		}
		if err := copyProxyLogs(*proxyLogs, cm.path("proxy.csv"), runStart, time.Now()); err != nil {
			logf("proxy logs not copied: %v", err)
		}
	}
	return nil
}

func r2Verify(ctx context.Context, cm *common, serverURL string, c uint64, iterations, warmup, reps int, cooldown time.Duration, phases *bench.Phases, meter *bench.CPUMeter) error {
	srv := bench.NewServer(serverURL, bench.NewHTTPClient(30*time.Second, 8))
	// anvil does not mine during the measurement, so the chain view stops
	// advancing; the block-age bound (which would then refuse it after L_max)
	// is switched off for this benchmark, as for the frozen-cache experiments.
	if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ReplayCheck: bench.BoolP(true), Frozen: bench.BoolP(false),
		MaxBlockAgeMs: bench.Int64P(0)}); err != nil {
		return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
	}
	defer srv.SetConfig(context.Background(), bench.RuntimeConfig{MaxBlockAgeMs: bench.Int64P(120000)})
	raw, err := bench.OpenRaw(cm.path("raw.csv"), r2Extra)
	if err != nil {
		return err
	}
	defer raw.Close()

	paths := []string{"accept", "reject", "replay"}
	for rep := 1; rep <= reps && ctx.Err() == nil; rep++ {
		blocks, err := srv.WaitReady(ctx, 1, time.Minute)
		if err != nil {
			return err
		}
		var target bench.BlockEntry
		for _, b := range blocks.Blocks {
			if b.Height == blocks.Tip-c {
				target = b
			}
		}
		if target.Height == 0 {
			target = blocks.Blocks[len(blocks.Blocks)-1]
		}

		stopMeter := meter.Start(ctx, cm.runID, "verify", rep)
		start := time.Now()
		var acceptMs []float64
		for i := 1; i <= iterations && ctx.Err() == nil; i++ {
			for k := 0; k < len(paths); k++ {
				path := paths[(i+k)%len(paths)] // rotate order to avoid position bias
				acct := bench.NewAccount(cm.master, "r2"+path[:2])
				code := acct.Code(target.Hash)
				switch path {
				case "reject":
					code = bench.WrongCode(acct, blocks.Blocks)
				case "replay":
					if v, err := srv.Verify(ctx, acct.ID, code); err != nil || !v.Valid {
						return fmt.Errorf("replay setup: first use rejected (%s, %v)", v.Reason, err)
					}
				}
				v, verr := srv.Verify(ctx, acct.ID, code)
				r := bench.Row{
					RunID: cm.runID, Rep: rep, Iter: i, Op: "verify", Chain: cm.chain, Node: "server",
					Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
					Extra: map[string]any{"path": path, "handler_ms": v.HandlerMs, "roundtrip_ms": v.RoundTripMs,
						"account_id": acct.ID, "warmup": i <= warmup},
				}
				if verr != nil {
					r.Outcome, r.Reason = bench.Reject, "error"
				}
				raw.Write(r)
				if path == "accept" && i > warmup {
					acceptMs = append(acceptMs, v.RoundTripMs)
				}
			}
		}
		phases.Add(cm.runID, "verify", start, time.Now())
		stopMeter()
		logf("verify rep %d/%d: accept round trip median %s ms", rep, reps, bench.Ms(bench.Median(acceptMs)))
		if rep < reps {
			_ = sleepCtx(ctx, cooldown)
		}
	}
	return raw.Flush()
}

// settleWarm waits until two consecutive refreshes are fast, i.e. Helios
// answers from its in-memory block cache rather than proving older blocks.
func settleWarm(ctx context.Context, srv *bench.Server) {
	deadline := time.Now().Add(3 * time.Minute)
	consecutive := 0
	for time.Now().Before(deadline) && ctx.Err() == nil {
		res, err := srv.Refresh(ctx)
		if err == nil && res.ElapsedMs <= 250 {
			consecutive++
			if consecutive >= 2 {
				return
			}
		} else {
			consecutive = 0
			if err == nil {
				logf("  waiting for the light node to settle (refresh %.0f ms)", res.ElapsedMs)
			}
		}
		_ = sleepCtx(ctx, 2*time.Second)
	}
	logf("light node still cold after 3 min, measuring anyway")
}

func r2Refresh(ctx context.Context, cm *common, srv *bench.Server, chain string, modes []string, iterations, warmup, reps, gapReps int, gap, cooldown time.Duration, phases *bench.Phases, meter *bench.CPUMeter) error {
	out, err := bench.OpenCSV(cm.path("refresh.csv"), refreshCols)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{Frozen: bench.BoolP(true)}); err != nil {
		return fmt.Errorf("light server admin API (ADMIN_API=1?): %w", err)
	}
	defer srv.SetConfig(context.Background(), bench.RuntimeConfig{Frozen: bench.BoolP(false)})

	for _, mode := range modes {
		n := reps
		wait := time.Duration(0)
		if mode != "back-to-back" {
			n, wait = gapReps, gap
		}
		for rep := 1; rep <= n && ctx.Err() == nil; rep++ {
			if mode == "back-to-back" {
				settleWarm(ctx, srv)
			}
			stopMeter := meter.Start(ctx, cm.runID, "refresh "+mode, rep)
			start := time.Now()
			var lat []float64
			for i := 1; i <= iterations && ctx.Err() == nil; i++ {
				t0 := time.Now()
				res, err := srv.Refresh(ctx)
				m := map[string]any{
					"run_id": cm.runID, "rep": rep, "iter": i, "mode": mode,
					"latency_ms": res.ElapsedMs, "roundtrip_ms": res.RoundTripMs, "n_hashes": res.Blocks,
					"attempts": res.Attempts, "parent_mismatches": res.ParentMismatches,
					"ts_start": t0, "ts_end": time.Now(), "warmup": i <= warmup,
				}
				if err != nil {
					m["error"] = err.Error()
				} else if i > warmup {
					lat = append(lat, res.ElapsedMs)
				}
				_ = out.WriteMap(m)
				if wait > 0 {
					_ = sleepCtx(ctx, wait-time.Since(t0))
				}
			}
			_ = out.Flush()
			phases.Add(cm.runID, "refresh "+mode, start, time.Now())
			stopMeter()
			logf("refresh %s rep %d/%d (%s): median %s ms", mode, rep, n, chain, bench.Ms(bench.Median(lat)))
			if rep < n && wait == 0 {
				_ = sleepCtx(ctx, cooldown)
			}
		}
	}
	return nil
}

// copyProxyLogs merges the rpcproxy logs within [from, to] into one CSV.
func copyProxyLogs(dir, out string, from, to time.Time) error {
	files, _ := filepath.Glob(filepath.Join(dir, "*.csv"))
	if len(files) == 0 {
		return fmt.Errorf("no logs in %s", dir)
	}
	w, err := bench.OpenCSV(out, []string{"ts", "upstream", "method", "path", "status", "req_bytes", "resp_bytes", "latency_ms", "blocked"})
	if err != nil {
		return err
	}
	defer w.Close()
	for _, f := range files {
		rs, err := bench.ReadCSV(f)
		if err != nil {
			return err
		}
		for _, r := range rs {
			ts := r.T("ts")
			if ts.Before(from) || ts.After(to) {
				continue
			}
			m := map[string]any{}
			for k, v := range r {
				m[k] = v
			}
			_ = w.WriteMap(m)
		}
	}
	return nil
}

func summarizeR2(dir string) error {
	rs, _ := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	refresh, _ := bench.ReadCSV(filepath.Join(dir, "refresh.csv"))
	proxy, _ := bench.ReadCSV(filepath.Join(dir, "proxy.csv"))

	var rep bench.Report
	var notes []string

	// Verify paths.
	vt := bench.NewTable("Jalur", "n", "Handler median [95% CI] (ms)", "Round trip median [95% CI] (ms)", "Round trip p95", "CV round trip", "Hasil sesuai")
	allOK := true
	for _, p := range []string{"accept", "reject", "replay"} {
		sel := bench.Filter(rs, func(r bench.Record) bool { return r["path"] == p && !r.B("warmup") })
		if len(sel) == 0 {
			continue
		}
		want := map[string]string{"accept": "", "reject": "no_match", "replay": "replay"}[p]
		match := 0
		for _, r := range sel {
			if (p == "accept" && r["outcome"] == bench.Accept) || (p != "accept" && r["reason"] == want) {
				match++
			}
		}
		if match != len(sel) {
			allOK = false
			notes = append(notes, fmt.Sprintf("jalur %s: %d/%d hasil sesuai", p, match, len(sel)))
		}
		rt := bench.Floats(sel, "roundtrip_ms")
		vt.Add(p, fmt.Sprint(len(sel)), bench.MedCI(bench.Floats(sel, "handler_ms")), bench.MedCI(rt),
			bench.Ms(bench.Quantile(rt, 0.95)), fmt.Sprintf("%.3f", bench.CV(rt)), bench.Ratio(match, len(sel)))
	}

	// Cache refresh.
	ft := bench.NewTable("Refresh cache", "n", "Median [95% CI] (ms)", "p95", "Gagal", "Retry parent-hash")
	byMode := map[string][]bench.Record{}
	var modeOrder []string
	for _, r := range refresh {
		if _, ok := byMode[r["mode"]]; !ok {
			modeOrder = append(modeOrder, r["mode"])
		}
		byMode[r["mode"]] = append(byMode[r["mode"]], r)
	}
	for _, m := range modeOrder {
		sel := bench.Filter(byMode[m], func(r bench.Record) bool { return !r.B("warmup") && r["error"] == "" })
		failed := len(bench.Filter(byMode[m], func(r bench.Record) bool { return r["error"] != "" }))
		retries := len(bench.Filter(byMode[m], func(r bench.Record) bool { return r.I("parent_mismatches") > 0 }))
		lat := bench.Floats(sel, "latency_ms")
		ft.Add(m, fmt.Sprint(len(sel)), bench.MedCI(lat), bench.Ms(bench.Quantile(lat, 0.95)), fmt.Sprint(failed), fmt.Sprint(retries))
	}

	// Helios traffic during refresh windows.
	type window struct{ s, e time.Time }
	var wins []window
	for _, r := range refresh {
		wins = append(wins, window{r.T("ts_start"), r.T("ts_end")})
	}
	sort.Slice(wins, func(i, j int) bool { return wins[i].s.Before(wins[j].s) })
	inWin := func(t time.Time) int {
		i := sort.Search(len(wins), func(i int) bool { return wins[i].e.After(t) || wins[i].e.Equal(t) })
		if i < len(wins) && !t.Before(wins[i].s) {
			return i
		}
		return -1
	}
	var winDur, totalDur float64
	for _, w := range wins {
		winDur += w.e.Sub(w.s).Seconds()
	}
	if len(proxy) > 0 {
		totalDur = proxy[len(proxy)-1].T("ts").Sub(proxy[0].T("ts")).Seconds()
	}
	type agg struct {
		inReq, outReq  int
		inBytes        float64
		methods        map[string]int
		refreshesTouch map[int]bool
	}
	ups := map[string]*agg{}
	for _, p := range proxy {
		a := ups[p["upstream"]]
		if a == nil {
			a = &agg{methods: map[string]int{}, refreshesTouch: map[int]bool{}}
			ups[p["upstream"]] = a
		}
		if i := inWin(p.T("ts")); i >= 0 {
			a.inReq++
			a.inBytes += p.F("req_bytes") + p.F("resp_bytes")
			a.methods[p["method"]]++
			a.refreshesTouch[i] = true
		} else {
			a.outReq++
		}
	}
	tt := bench.NewTable("Tujuan lalu lintas Helios saat refresh", "Request (dalam jendela refresh)", "Byte", "Refresh yang memicu request", "Request/s di luar refresh", "Method teratas")
	execTouched := 0
	if a := ups["exec"]; a != nil {
		execTouched = len(a.refreshesTouch)
	}
	tt.Add("lokal (tanpa keluar ke RPC eksekusi)", "–", "–", fmt.Sprintf("%d/%d refresh", len(wins)-execTouched, len(wins)), "–", "–")
	var conclusion string
	for _, name := range []string{"exec", "cons"} {
		a := ups[name]
		label := map[string]string{"exec": "RPC eksekusi (Tenderly)", "cons": "RPC konsensus"}[name]
		if a == nil {
			tt.Add(label, "0", "0", "0", "–", "–")
			continue
		}
		outRate := "–"
		if totalDur-winDur > 0 {
			outRate = fmt.Sprintf("%.2f", float64(a.outReq)/(totalDur-winDur))
		}
		tt.Add(label, fmt.Sprint(a.inReq), fmt.Sprintf("%.0f", a.inBytes),
			fmt.Sprintf("%d/%d", len(a.refreshesTouch), len(wins)), outRate, topMethods(a.methods, 3))
	}
	switch {
	case len(proxy) == 0:
		conclusion = "Data proxy tidak ada; jalur data cache belum bisa disimpulkan."
	case len(wins) > 0 && execTouched*20 <= len(wins):
		conclusion = fmt.Sprintf("%d hash per refresh disajikan lokal oleh Helios: hanya %d/%d refresh memicu request ke RPC eksekusi.", maxNHashes(refresh), execTouched, len(wins))
	default:
		conclusion = fmt.Sprintf("Refresh mengambil dari RPC eksekusi (Tenderly): %d/%d refresh memicu request, rata-rata %.1f request per refresh.",
			execTouched, len(wins), float64(ups["exec"].inReq)/float64(len(wins)))
	}

	cpuPhase, cpuPhaseErr := bench.CPUPhaseTable(filepath.Join(dir, "cpu_phase.csv"))
	cpuT, cpuErr := bench.CPUByPhase(dir)

	conc := verdict(allOK, strings.Join(notes, "; "))
	rep.Header(header(dir, "R2 — Verifikasi dan cache", rs, bench.EnvValue(dir, "Server http://wbotp-server:8080 w"), "3", conc))
	rep.H2("Jalur verifikasi")
	rep.P("Satu akun baru per iterasi. Warm-up dibuang. CI median: order statistic, distribution-free.")
	rep.Table(vt)
	rep.H2("CPU per container")
	rep.P("Utama: delta waktu CPU cgroup tiap container antara awal dan akhir fase (akurat untuk fase yang pendek). 100%% = satu core penuh; server dibatasi 1 CPU. Fase verify mencakup klien dan server yang berjalan bersamaan di container terpisah.")
	if cpuPhaseErr != nil {
		rep.P("cpu_phase.csv tidak tersedia: %v", cpuPhaseErr)
	} else {
		rep.Table(cpuPhase)
	}
	rep.P("Pelengkap: sampel `docker stats` ±1 s (cpu.csv). Fase yang lebih pendek dari 1 s tidak punya sampel.")
	if cpuErr != nil {
		rep.P("cpu.csv/phases.csv tidak tersedia: %v", cpuErr)
	} else {
		rep.Table(cpuT)
	}
	rep.H2("Refresh cache")
	rep.P("Waktu di dalam handler `/cache` (tanpa overhead HTTP). Poller server dibekukan selama pengukuran.")
	rep.Table(ft)
	rep.H2("Jalur data cache")
	rep.Table(tt)
	rep.P("**Kesimpulan jalur data cache:** %s", conclusion)
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}

func topMethods(m map[string]int, n int) string {
	type kc struct {
		k string
		c int
	}
	var l []kc
	for k, c := range m {
		l = append(l, kc{k, c})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].c > l[j].c })
	var parts []string
	for i := 0; i < len(l) && i < n; i++ {
		parts = append(parts, fmt.Sprintf("%s (%d)", strings.ReplaceAll(l[i].k, "|", "/"), l[i].c))
	}
	if len(parts) == 0 {
		return "–"
	}
	return strings.Join(parts, ", ")
}

func maxNHashes(rs []bench.Record) int {
	m := 0
	for _, r := range rs {
		if n := r.I("n_hashes"); n > m {
			m = n
		}
	}
	return m
}

var _ = os.Stat
