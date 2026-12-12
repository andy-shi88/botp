package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R8 — open-loop load test. Requests are launched on a fixed schedule per
// stage regardless of how many are still in flight (no coordinated omission:
// latency_ms is measured from the scheduled send time; service_ms from the
// actual send). Every request uses a fresh account so the consumed-state never
// rejects legitimate load. Stages step up the rate until p95 exceeds the limit
// fixed before the test.
var r8Extra = []string{"target_rps", "stage", "service_ms", "handler_ms", "send_lag_ms", "account_id"}

var stageCols = []string{"run_id", "stage", "target_rps", "start", "end", "sent", "completed", "achieved_rps",
	"p50_ms", "p95_ms", "p99_ms", "error_pct", "accept_pct", "dropped"}

type r8Code struct {
	acct string
	code string
}

func runR8(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r8", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	url := fs.String("url", "http://wbotp-server:8080", "auth server (https:// for TLS)")
	rates := fs.String("rates", "100,250,500,1000,2000,3000,4000,6000,8000,12000", "target rates (req/s) per stage")
	stage := fs.Duration("stage", 60*time.Second, "duration of each stage")
	p95Limit := fs.Float64("p95-limit-ms", 50, "stop after the first stage whose p95 exceeds this (fixed before the test)")
	maxInflight := fs.Int("max-inflight", 20000, "requests in flight above this are dropped and counted")
	c := fs.Uint64("c", 3, "client offset c")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC, used to mine blocks before the test (empty: skip)")
	admin := fs.Bool("admin", true, "freeze the server cache through /admin/config (needs ADMIN_API=1)")
	cpuNames := fs.String("cpu-containers", "wbotp-server,wbotp-bench,wbotp-redis", "containers measured per stage via the docker socket (empty on a remote generator)")
	_ = fs.Parse(args)
	if err := cm.finish("R8"); err != nil {
		return err
	}
	rs, err := parseInts(*rates)
	if err != nil {
		return err
	}

	srv := bench.NewServer(*url, bench.NewHTTPClient(10*time.Second, 4096))
	if *anvilURL != "" {
		// A fresh anvil sits at block 0, which no account can use (codes must
		// be for a block above the account's last consumed height, initially 0).
		anvil, err := bench.DialAnvil(*anvilURL)
		if err != nil {
			return err
		}
		if err := anvil.Mine(ctx, 10); err != nil {
			return fmt.Errorf("anvil_mine: %w", err)
		}
		if _, err := srv.Refresh(ctx); err != nil {
			return err
		}
	}
	if *admin {
		if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{Frozen: bench.BoolP(true), MaxCacheAgeMs: bench.Int64P(0), MaxBlockAgeMs: bench.Int64P(0), ReplayCheck: bench.BoolP(true)}); err != nil {
			return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
		}
		defer srv.SetConfig(context.Background(), bench.RuntimeConfig{Frozen: bench.BoolP(false), MaxCacheAgeMs: bench.Int64P(36000), MaxBlockAgeMs: bench.Int64P(120000)})
	}
	blocks, err := srv.WaitReady(ctx, 1, time.Minute)
	if err != nil {
		return err
	}
	target := blocks.Blocks[0]
	for _, b := range blocks.Blocks {
		if b.Height == blocks.Tip-*c {
			target = b
		}
	}

	// Producers keep a buffer of ready (account, code) pairs so code derivation
	// is not on the measured path.
	codes := make(chan r8Code, 200_000)
	pctx, pcancel := context.WithCancel(ctx)
	defer pcancel()
	for i := 0; i < 4; i++ {
		go func() {
			for {
				a := bench.NewAccount(cm.master, "r8")
				select {
				case codes <- r8Code{a.ID, a.Code(target.Hash)}:
				case <-pctx.Done():
					return
				}
			}
		}()
	}

	raw, err := bench.OpenRaw(cm.path("raw.csv"), r8Extra)
	if err != nil {
		return err
	}
	defer raw.Close()
	stages, err := bench.OpenCSV(cm.path("stages.csv"), stageCols)
	if err != nil {
		return err
	}
	defer stages.Close()
	phases, err := bench.OpenPhases(cm.path("phases.csv"))
	if err != nil {
		return err
	}
	defer phases.Close()
	var meter *bench.CPUMeter
	if names := splitList(*cpuNames); len(names) > 0 {
		if meter, err = bench.NewCPUMeter(cm.path("cpu_phase.csv"), names); err != nil {
			return err
		}
		defer meter.Close()
	}

	var inflight atomic.Int64
	for si, rate := range rs {
		if ctx.Err() != nil {
			break
		}
		type sample struct {
			lat    float64
			ok     bool
			accept bool
		}
		var mu sync.Mutex
		var samples []sample
		var wg sync.WaitGroup
		var dropped atomic.Int64
		var sent int

		stopMeter := meter.Start(ctx, cm.runID, fmt.Sprintf("stage %d (%d req/s)", si+1, rate), si+1)
		start := time.Now()
		end := start.Add(*stage)
		// Request k is due at start + k/rate and is sent as soon as that time
		// has come, not one interval later: the previous ticker loop only sent
		// k once floor(elapsed*rate) > k, i.e. at (k+1)/rate, so every latency
		// carried a spurious 1/rate (10 ms at 100 req/s) plus up to 1 ms of
		// ticker batching. When the dispatcher falls behind (high rates), it
		// sends without sleeping, and the lag stays in latency_ms as intended
		// for an open-loop test.
		interval := time.Second / time.Duration(rate)
		for ; ; sent++ {
			k := sent
			scheduled := start.Add(time.Duration(k) * interval)
			if !scheduled.Before(end) || ctx.Err() != nil {
				break
			}
			if d := time.Until(scheduled); d > 0 {
				t := time.NewTimer(d)
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
				}
				if ctx.Err() != nil {
					break
				}
			}
			if inflight.Load() >= int64(*maxInflight) {
				dropped.Add(1)
				raw.Write(bench.Row{RunID: cm.runID, Rep: si + 1, Iter: k + 1, Op: "verify", Chain: cm.chain, Node: "server",
					Outcome: bench.Reject, Reason: "client_overload", TS: scheduled,
					Extra: map[string]any{"target_rps": rate, "stage": si + 1}})
				continue
			}
			pair := <-codes
			inflight.Add(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer inflight.Add(-1)
				lag := bench.Since(scheduled)
				v, verr := srv.Verify(ctx, pair.acct, pair.code)
				lat := bench.Since(scheduled)
				row := bench.Row{RunID: cm.runID, Rep: si + 1, Iter: k + 1, Op: "verify", Chain: cm.chain, Node: "server",
					Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: lat, TS: scheduled,
					Extra: map[string]any{"target_rps": rate, "stage": si + 1, "service_ms": v.RoundTripMs,
						"handler_ms": v.HandlerMs, "send_lag_ms": lag, "account_id": pair.acct}}
				if verr != nil {
					row.Outcome = bench.Reject
					row.Reason, _ = bench.ErrReason(verr)
				}
				raw.Write(row)
				mu.Lock()
				samples = append(samples, sample{lat, verr == nil, v.Valid})
				mu.Unlock()
			}()
		}
		stageEnd := time.Now()
		stopMeter()
		waitTimeout(&wg, 30*time.Second)
		phases.Add(cm.runID, fmt.Sprintf("stage %d (%d req/s)", si+1, rate), start, stageEnd)

		mu.Lock()
		var lats []float64
		okN, accN := 0, 0
		for _, s := range samples {
			if s.ok {
				okN++
				lats = append(lats, s.lat)
			}
			if s.accept {
				accN++
			}
		}
		completed := len(samples)
		mu.Unlock()
		dur := stageEnd.Sub(start).Seconds()
		errPct := 100 * float64(completed-okN+int(dropped.Load())) / math.Max(float64(sent), 1)
		p95 := bench.Quantile(lats, 0.95)
		_ = stages.WriteMap(map[string]any{
			"run_id": cm.runID, "stage": si + 1, "target_rps": rate, "start": start, "end": stageEnd,
			"sent": sent, "completed": completed, "achieved_rps": float64(okN) / dur,
			"p50_ms": bench.Quantile(lats, 0.5), "p95_ms": p95, "p99_ms": bench.Quantile(lats, 0.99),
			"error_pct": errPct, "accept_pct": 100 * float64(accN) / math.Max(float64(completed), 1), "dropped": dropped.Load(),
		})
		_ = stages.Flush()
		_ = raw.Flush()
		logf("stage %d: target %d req/s, achieved %.0f req/s, p95 %s ms, errors %.2f%%", si+1, rate, float64(okN)/dur, bench.Ms(p95), errPct)
		if completed > 0 && accN*100 < completed*99 {
			logf("only %d/%d accepted: the load is being rejected, check the server", accN, completed)
		}
		if math.IsNaN(p95) || p95 > *p95Limit {
			logf("p95 above %.0f ms: stopping", *p95Limit)
			break
		}
	}
	return nil
}

func waitTimeout(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

func summarizeR8(dir string) error {
	st, err := bench.ReadCSV(filepath.Join(dir, "stages.csv"))
	if err != nil {
		return err
	}
	cpu, _ := bench.ReadCSV(filepath.Join(dir, "cpu_phase.csv"))
	limit := bench.EnvValue(dir, "Batas p95 (ms)")
	tls := bench.EnvValue(dir, "TLS")

	var containers []string
	seen := map[string]bool{}
	for _, c := range cpu {
		if !seen[c["container"]] {
			seen[c["container"]] = true
			containers = append(containers, c["container"])
		}
	}
	sort.Strings(containers)
	head := []string{"Target (req/s)", "Tercapai (req/s)", "p50 (ms)", "p95 (ms)", "p99 (ms)", "Error %", "Diterima %"}
	for _, c := range containers {
		head = append(head, "CPU "+strings.TrimPrefix(c, "wbotp-"))
	}
	t := bench.NewTable(head...)

	var lim float64
	fmt.Sscan(limit, &lim)
	best := 0.0
	var p50s, p95s, p99s []bench.Point
	for _, s := range st {
		row := []string{s["target_rps"], fmt.Sprintf("%.0f", s.F("achieved_rps")), bench.Ms(s.F("p50_ms")),
			bench.Ms(s.F("p95_ms")), bench.Ms(s.F("p99_ms")), fmt.Sprintf("%.2f", s.F("error_pct")), bench.S1(s.F("accept_pct"))}
		for _, c := range containers {
			v := "–"
			for _, r := range cpu {
				if r["container"] == c && r["rep"] == s["stage"] {
					v = bench.Pct(r.F("cpu_pct"))
				}
			}
			row = append(row, v)
		}
		t.Add(row...)
		if lim > 0 && s.F("p95_ms") <= lim && s.F("error_pct") < 1 && s.F("accept_pct") >= 99 {
			best = math.Max(best, s.F("achieved_rps"))
		}
		x := s.F("achieved_rps")
		p50s = append(p50s, bench.NaNPoint(x, s.F("p50_ms")))
		p95s = append(p95s, bench.NaNPoint(x, s.F("p95_ms")))
		p99s = append(p99s, bench.NaNPoint(x, s.F("p99_ms")))
	}
	ch := bench.Chart{Title: "R8 latensi vs laju tercapai", XLabel: "laju tercapai (req/s)", YLabel: "latensi (ms, log)",
		LogY: true, Lines: true, Series: []bench.Series{{Name: "p50", Points: p50s}, {Name: "p95", Points: p95s}, {Name: "p99", Points: p99s}}}
	if err := ch.WriteSVG(filepath.Join(dir, "latency_vs_rate.svg")); err != nil {
		return err
	}

	var rep bench.Report
	raw, _ := bench.ReadCSV(filepath.Join(dir, "stages.csv"))
	h := header(dir, "R8 — Uji beban konkuren", raw, bench.EnvValue(dir, "Server http://wbotp-server:8080 w"), "3",
		fmt.Sprintf("throughput maksimum %.0f req/s pada p95 ≤ %s ms", best, limit))
	h.Chain = "anvil (cache dibekukan)"
	if len(raw) > 0 {
		h.Date = raw[0].T("start")
	}
	rep.Header(h)
	rep.P("CPU: delta waktu CPU cgroup per container selama tiap tahap (100%% = satu core). Generator open-loop (wbotp-bench r8), bukan closed-loop: latensi diukur dari jadwal kirim. Batas p95 yang ditetapkan sebelum uji: **%s ms**. Lokasi generator: %s.", limit, bench.EnvValue(dir, "Host generator"))
	rep.Table(t)
	rep.P("**Throughput maksimum pada p95 ≤ %s ms: %.0f req/s (%.0f/menit), TLS %s.**", limit, best, best*60, tls)
	rep.P("Gambar: `latency_vs_rate.svg`.")
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}
