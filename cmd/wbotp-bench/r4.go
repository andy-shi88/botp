package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	mrand "math/rand/v2"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R4 — end-to-end on one real chain, WB-OTP (w=7, c=3) against the bOTP
// configuration (w=1, c=0, a reimplementation of the w/c setting, not the
// original code). Two servers share one Helios node and differ only in w.
// Each trial: client fetches its tip from a public node, signs tip−c, waits the
// input delay, then submits. Trials of both schemes are interleaved randomly.
var r4Extra = []string{"scheme", "input_delay_s", "tip_client", "tip_server", "delta", "client_node", "parallelism",
	"block_used", "gen_ms", "verify_ms", "total_ms", "gen_failures", "account_id", "block_age_ms", "tip_age_ms"}

type r4Job struct {
	idx    int
	scheme string
	delay  int
	trial  int
}

func runR4(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r4", flag.ExitOnError)
	var cm common
	cm.register(fs, "mainnet")
	wbotpURL := fs.String("wbotp-server", "http://wbotp-server-light:8080", "server configured with w=7")
	botpURL := fs.String("botp-server", "http://wbotp-server-botp:8080", "server configured with w=1")
	wbotpC := fs.Uint64("wbotp-c", 3, "client offset for WB-OTP")
	botpC := fs.Uint64("botp-c", 0, "client offset for bOTP")
	nodes := fs.String("nodes", "", "client RPC nodes (default: 10 mainnet nodes / sepolia list)")
	delays := fs.String("delays", "0,5,10,20,30,45", "input delays (s)")
	trials := fs.Int("trials", 200, "trials per (scheme, delay)")
	parallel := fs.Int("parallel", 10, "concurrent workers (each its own accounts)")
	spacing := fs.Duration("spacing", 12*time.Second, "minimum time between a worker's trial starts")
	schemes := fs.String("schemes", "wbotp,botp", "schemes to run")
	_ = fs.Parse(args)
	if err := cm.finish("R4"); err != nil {
		return err
	}
	ds, err := parseInts(*delays)
	if err != nil {
		return err
	}
	nodeList := splitList(*nodes)
	if len(nodeList) == 0 {
		nodeList = bench.DefaultNodes(cm.chain)
	}
	pool, err := bench.DialPool(nodeList)
	if err != nil {
		return err
	}

	servers := map[string]*bench.Server{
		"wbotp": bench.NewServer(*wbotpURL, nil),
		"botp":  bench.NewServer(*botpURL, nil),
	}
	cs := map[string]uint64{"wbotp": *wbotpC, "botp": *botpC}
	var jobs []r4Job
	for _, s := range splitList(*schemes) {
		if _, ok := servers[s]; !ok {
			return fmt.Errorf("unknown scheme %q", s)
		}
		if _, err := servers[s].WaitReady(ctx, 1, 15*time.Minute); err != nil {
			return err
		}
		if err := servers[s].WaitPastFloor(ctx, cs[s], 5*time.Minute); err != nil {
			return err
		}
		for _, d := range ds {
			for t := 1; t <= *trials; t++ {
				jobs = append(jobs, r4Job{scheme: s, delay: d, trial: t})
			}
		}
	}
	mrand.Shuffle(len(jobs), func(i, j int) { jobs[i], jobs[j] = jobs[j], jobs[i] })
	for i := range jobs {
		jobs[i].idx = i
	}

	raw, err := bench.OpenRaw(cm.path("raw.csv"), r4Extra)
	if err != nil {
		return err
	}
	defer raw.Close()

	maxDelay := 0
	for _, d := range ds {
		maxDelay = max(maxDelay, d)
	}
	est := time.Duration(len(jobs)) * (*spacing + time.Duration(maxDelay/2)*time.Second) / time.Duration(*parallel)
	logf("R4: %d trials, %d workers, ~%s", len(jobs), *parallel, est.Round(time.Minute))

	queue := make(chan r4Job)
	var done atomic.Int64
	var wg sync.WaitGroup
	for wk := 0; wk < *parallel; wk++ {
		wg.Add(1)
		go func(wk int) {
			defer wg.Done()
			_ = sleepCtx(ctx, *spacing*time.Duration(wk)/time.Duration(*parallel))
			for job := range queue {
				start := time.Now()
				r4Trial(ctx, &cm, job, servers[job.scheme], cs[job.scheme], pool, *parallel, raw)
				if n := done.Add(1); n%50 == 0 {
					logf("  %d/%d trials", n, len(jobs))
					_ = raw.Flush()
				}
				_ = sleepCtx(ctx, *spacing-time.Since(start))
			}
		}(wk)
	}
	for _, j := range jobs {
		select {
		case queue <- j:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(queue)
	wg.Wait()
	return raw.Flush()
}

func r4Trial(ctx context.Context, cm *common, job r4Job, srv *bench.Server, c uint64, pool *bench.Pool, parallel int, raw *bench.RawWriter) {
	acct := bench.NewAccount(cm.master, "r4"+job.scheme)
	extra := map[string]any{
		"scheme": job.scheme, "input_delay_s": job.delay, "parallelism": parallel, "account_id": acct.ID,
	}
	row := bench.Row{RunID: cm.runID, Rep: 1, Iter: job.trial, Op: "e2e", Chain: cm.chain, Extra: extra}

	g, failures, err := pool.GenerateWithFailover(ctx, job.idx%len(pool.URLs), c, acct.Secret)
	extra["gen_failures"] = failures
	if err != nil {
		row.Outcome = bench.Reject
		row.Reason, _ = bench.ErrReason(err)
		row.TS = time.Now()
		raw.Write(row)
		return
	}
	row.Node = bench.Host(g.Node)
	extra["client_node"] = g.Node
	extra["tip_client"] = g.TipBlock
	extra["block_used"] = g.Height
	extra["gen_ms"] = g.GenMs

	_ = sleepCtx(ctx, time.Duration(job.delay)*time.Second)
	v, verr := srv.Verify(ctx, acct.ID, g.Code)
	row.TS = v.Sent
	row.Outcome, row.Reason = v.Outcome(), v.Reason
	if verr != nil {
		row.Outcome = bench.Reject
		row.Reason, _ = bench.ErrReason(verr)
	}
	extra["tip_server"] = v.Tip
	extra["delta"] = int64(g.TipBlock) - int64(v.Tip)
	extra["verify_ms"] = v.RoundTripMs
	extra["block_age_ms"] = v.BlockAgeMs
	extra["tip_age_ms"] = v.TipAgeMs
	row.LatencyMs = g.GenMs + v.RoundTripMs
	extra["total_ms"] = bench.Since(g.Done.Add(-time.Duration(g.GenMs * float64(time.Millisecond))))
	raw.Write(row)
}

func summarizeR4(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	type key struct {
		scheme string
		delay  int
	}
	groups := map[key][]bench.Record{}
	delaySet := map[int]bool{}
	var schemes []string
	seen := map[string]bool{}
	for _, r := range rs {
		k := key{r["scheme"], r.I("input_delay_s")}
		groups[k] = append(groups[k], r)
		delaySet[k.delay] = true
		if !seen[k.scheme] {
			seen[k.scheme] = true
			schemes = append(schemes, k.scheme)
		}
	}
	sort.Slice(schemes, func(i, j int) bool { return schemes[i] > schemes[j] }) // wbotp first
	delays := sortedKeys(delaySet)
	label := map[string]string{"wbotp": "WB-OTP", "botp": "bOTP"}

	t := bench.NewTable("Skema", "Jeda (s)", "n", "Diterima [95% CI]", "Reject (jumlah)", "Latensi median (ms)", "p95 (ms)")
	var chart bench.Chart
	chart.Title = "Tingkat penerimaan vs jeda input"
	chart.XLabel = "jeda input (s)"
	chart.YLabel = "diterima (%)"
	chart.Lines = true
	chart.YMin, chart.YMax = ptr(0.0), ptr(100.0)
	rate := map[key]float64{}
	for _, s := range schemes {
		ser := bench.Series{Name: label[s]}
		for _, d := range delays {
			g := groups[key{s, d}]
			if len(g) == 0 {
				continue
			}
			acc := bench.CountAccept(g)
			rej := bench.Filter(g, func(r bench.Record) bool { return r["outcome"] != bench.Accept })
			ok := bench.Filter(g, func(r bench.Record) bool {
				return r["reason"] != "error" && r["reason"] != "http_429" && r["reason"] != "timeout"
			})
			lat := bench.Floats(ok, "latency_ms")
			t.Add(label[s], fmt.Sprint(d), fmt.Sprint(len(g)), bench.Ratio(acc, len(g)), countBy(rej, "reason"),
				bench.Ms(bench.Median(lat)), bench.Ms(bench.Quantile(lat, 0.95)))
			lo, hi := bench.Wilson(acc, len(g))
			p := 100 * float64(acc) / float64(len(g))
			rate[key{s, d}] = p
			ser.Points = append(ser.Points, bench.Point{X: float64(d), Y: p, Lo: 100 * lo, Hi: 100 * hi})
		}
		chart.Series = append(chart.Series, ser)
	}
	if err := chart.WriteSVG(filepath.Join(dir, "acceptance_vs_delay.svg")); err != nil {
		return err
	}

	allOK := true
	var worse []string
	for _, d := range delays {
		if _, ok := rate[key{"botp", d}]; !ok {
			continue
		}
		if rate[key{"wbotp", d}] < rate[key{"botp", d}] {
			allOK = false
			worse = append(worse, fmt.Sprintf("%d s", d))
		}
	}

	var rep bench.Report
	rep.Header(header(dir, "R4 — End-to-end WB-OTP vs bOTP", rs, "7 (WB-OTP), 1 (bOTP)", "3 (WB-OTP), 0 (bOTP)",
		verdict(allOK, "WB-OTP lebih rendah dari bOTP pada jeda "+strings.Join(worse, ", "))))
	par := "?"
	if len(rs) > 0 {
		par = rs[0]["parallelism"]
	}
	rep.P("bOTP di sini adalah reimplementasi konfigurasi w = 1, c = 0, bukan kode asli [15]. Paralelisme: %s worker; jarak antarpercobaan per worker ≥ satu interval blok. Latensi = generasi + round trip verifikasi (tanpa jeda input).", par)
	rep.Table(t)
	rep.H2("Distribusi δ = tip_klien − tip_server")
	for _, s := range schemes {
		var all []bench.Record
		for _, d := range delays {
			all = append(all, groups[key{s, d}]...)
		}
		ok := bench.Filter(all, func(r bench.Record) bool { return r["tip_server"] != "" && r["tip_server"] != "0" })
		rep.P("**%s**: %s", label[s], deltaDist(ok))
	}
	rep.P("Gambar: `acceptance_vs_delay.svg` (garis per skema, error bar Wilson 95%%).")
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}

func deltaDist(rs []bench.Record) string {
	m := map[int]int{}
	for _, r := range rs {
		m[r.I("delta")]++
	}
	var ks []int
	for k := range m {
		ks = append(ks, k)
	}
	sort.Ints(ks)
	var parts []string
	for _, k := range ks {
		parts = append(parts, fmt.Sprintf("`%+d: %d`", k, m[k]))
	}
	if len(parts) == 0 {
		return "–"
	}
	return strings.Join(parts, ", ")
}

func ptr[T any](v T) *T { return &v }

var _ = math.NaN
