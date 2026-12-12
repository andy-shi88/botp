package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R5 — availability while one dependency is down. The light-node server only
// reaches the internet through Helios, and Helios only through two rpcproxy
// instances (execution, consensus), so each scenario is one switch:
//
//	helios     stop the Helios container
//	exec       proxy drops all execution-RPC traffic
//	consensus  proxy drops all consensus-RPC traffic
//	internet   both proxies drop (server host offline)
//	exec0      only the first execution upstream drops (redundant-provider runs,
//	exec1      EXEC_UPSTREAM=a,b); likewise the second one
//	cons0      only the first consensus upstream drops (CONS_UPSTREAM=a,b)
//	cons1      only the second consensus upstream drops
//
// A valid login (fresh account, code from a public node) is sent every block
// interval before, during and after the fault.
var r5Extra = []string{"scenario", "phase", "t_since_fault_s", "cache_age_ms", "tip_server", "block_used", "account_id"}

func runR5(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r5", flag.ExitOnError)
	var cm common
	cm.register(fs, "mainnet")
	serverURL := fs.String("server", "http://wbotp-server-light:8080", "auth server on Helios")
	nodes := fs.String("nodes", "", "client RPC nodes")
	c := fs.Uint64("c", 3, "client offset c")
	scenarios := fs.String("scenarios", "helios,exec,consensus,internet", "scenarios to run, in order")
	before := fs.Duration("before", 2*time.Minute, "baseline before the fault")
	outage := fs.Duration("outage", 5*time.Minute, "fault duration")
	recoveryMax := fs.Duration("recovery-max", 15*time.Minute, "give up waiting for recovery after this")
	recoverK := fs.Int("recover-k", 3, "consecutive accepts that count as recovered")
	interval := fs.Duration("interval", 12*time.Second, "time between logins (one block)")
	heliosName := fs.String("helios-container", "wbotp-helios", "Helios container name")
	execProxy := fs.String("exec-proxy", "http://wbotp-exec-proxy:8080", "execution rpcproxy")
	consProxy := fs.String("cons-proxy", "http://wbotp-cons-proxy:8080", "consensus rpcproxy")
	blockMode := fs.String("block-mode", "drop", "proxy block mode: drop (connection closed) | hang (black hole) | 503")
	socket := fs.String("docker-socket", "/var/run/docker.sock", "docker socket (helios scenario)")
	_ = fs.Parse(args)
	if err := cm.finish("R5"); err != nil {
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
	srv := bench.NewServer(*serverURL, bench.NewHTTPClient(15*time.Second, 8))
	docker := bench.NewDocker(*socket)

	proxyCall := func(base, path string) error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s%s: HTTP %d", base, path, resp.StatusCode)
		}
		return nil
	}
	block := "/_proxy/block?mode=" + *blockMode
	faults := map[string][2]func() error{
		"helios": {
			func() error { return docker.Stop(ctx, *heliosName) },
			func() error { return docker.Start(ctx, *heliosName) },
		},
		"exec": {
			func() error { return proxyCall(*execProxy, block) },
			func() error { return proxyCall(*execProxy, "/_proxy/unblock") },
		},
		"consensus": {
			func() error { return proxyCall(*consProxy, block) },
			func() error { return proxyCall(*consProxy, "/_proxy/unblock") },
		},
		"internet": {
			func() error {
				if err := proxyCall(*execProxy, block); err != nil {
					return err
				}
				return proxyCall(*consProxy, block)
			},
			func() error {
				err1 := proxyCall(*execProxy, "/_proxy/unblock")
				err2 := proxyCall(*consProxy, "/_proxy/unblock")
				if err1 != nil {
					return err1
				}
				return err2
			},
		},
	}

	// One upstream of a role (rpcproxy failover, several upstreams per role).
	for _, role := range []struct{ name, proxy string }{{"exec", *execProxy}, {"cons", *consProxy}} {
		for i := 0; i < 4; i++ {
			q := fmt.Sprintf("&upstream=%d", i)
			base := role.proxy
			faults[fmt.Sprintf("%s%d", role.name, i)] = [2]func() error{
				func() error { return proxyCall(base, block+q) },
				func() error { return proxyCall(base, "/_proxy/unblock?upstream="+q[len("&upstream="):]) },
			}
		}
	}

	raw, err := bench.OpenRaw(cm.path("raw.csv"), r5Extra)
	if err != nil {
		return err
	}
	defer raw.Close()
	events, err := bench.OpenCSV(cm.path("events.csv"), []string{"run_id", "scenario", "event", "ts"})
	if err != nil {
		return err
	}
	defer events.Close()
	event := func(runID, sc, ev string, t time.Time) {
		_ = events.WriteMap(map[string]any{"run_id": runID, "scenario": sc, "event": ev, "ts": t})
		_ = events.Flush()
		logf("[%s] %s", sc, ev)
	}

	for _, sc := range splitList(*scenarios) {
		f, ok := faults[sc]
		if !ok {
			return fmt.Errorf("unknown scenario %q", sc)
		}
		runID := cm.runID + "-" + sc
		logf("[%s] waiting until the server accepts logins", sc)
		if err := r5WaitHealthy(ctx, &cm, srv, pool, *c, 20*time.Minute); err != nil {
			return err
		}

		var faultStart, faultEnd time.Time
		iter := 0
		send := func(phase string, ref time.Time) bench.VerifyResult {
			iter++
			acct := bench.NewAccount(cm.master, "r5")
			g, _, err := pool.GenerateWithFailover(ctx, iter%len(pool.URLs), *c, acct.Secret)
			if err != nil {
				// A client-side failure says nothing about the server: logged apart.
				reason, _ := bench.ErrReason(err)
				raw.Write(bench.Row{RunID: runID, Rep: 1, Iter: iter, Op: "client_gen", Chain: cm.chain,
					Outcome: bench.Fail, Reason: reason, TS: time.Now(),
					Extra: map[string]any{"scenario": sc, "phase": phase, "t_since_fault_s": time.Since(ref).Seconds()}})
				return bench.VerifyResult{}
			}
			v, verr := srv.Verify(ctx, acct.ID, g.Code)
			row := bench.Row{RunID: runID, Rep: 1, Iter: iter, Op: "auth", Chain: cm.chain, Node: bench.Host(g.Node),
				Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
				Extra: map[string]any{"scenario": sc, "phase": phase, "t_since_fault_s": v.Sent.Sub(ref).Seconds(),
					"cache_age_ms": v.CacheAgeMs, "tip_server": v.Tip, "block_used": g.Height, "account_id": acct.ID}}
			if verr != nil {
				row.Outcome = bench.Reject
				row.Reason, _ = bench.ErrReason(verr)
			}
			raw.Write(row)
			_ = raw.Flush()
			return v
		}

		// Baseline: t_since_fault_s is negative.
		plannedFault := time.Now().Add(*before)
		for time.Now().Before(plannedFault) && ctx.Err() == nil {
			t0 := time.Now()
			send("before", plannedFault)
			_ = sleepCtx(ctx, *interval-time.Since(t0))
		}

		faultStart = time.Now()
		if err := f[0](); err != nil {
			return fmt.Errorf("[%s] start fault: %w", sc, err)
		}
		event(runID, sc, "fault_start", faultStart)
		for time.Since(faultStart) < *outage && ctx.Err() == nil {
			t0 := time.Now()
			send("outage", faultStart)
			_ = sleepCtx(ctx, *interval-time.Since(t0))
		}

		faultEnd = time.Now()
		if err := f[1](); err != nil {
			return fmt.Errorf("[%s] end fault: %w", sc, err)
		}
		event(runID, sc, "fault_end", faultEnd)

		streak := 0
		var streakStart time.Time
		recovered := false
		for time.Since(faultEnd) < *recoveryMax && ctx.Err() == nil {
			t0 := time.Now()
			v := send("recovery", faultStart)
			if v.Valid {
				if streak == 0 {
					streakStart = v.Sent
				}
				streak++
				if streak >= *recoverK {
					event(runID, sc, "recovered", streakStart)
					recovered = true
					break
				}
			} else {
				streak = 0
			}
			_ = sleepCtx(ctx, *interval-time.Since(t0))
		}
		if !recovered {
			event(runID, sc, "not_recovered", time.Now())
		}
		if ctx.Err() != nil {
			// Never leave a dependency cut on interrupt.
			_ = f[1]()
			return ctx.Err()
		}
	}
	return nil
}

func r5WaitHealthy(ctx context.Context, cm *common, srv *bench.Server, pool *bench.Pool, c uint64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for i := 0; time.Now().Before(deadline) && ctx.Err() == nil; i++ {
		acct := bench.NewAccount(cm.master, "r5warm")
		if g, _, err := pool.GenerateWithFailover(ctx, i, c, acct.Secret); err == nil {
			if v, err := srv.Verify(ctx, acct.ID, g.Code); err == nil && v.Valid {
				return nil
			}
		}
		_ = sleepCtx(ctx, 10*time.Second)
	}
	return fmt.Errorf("server did not accept a login within %s", timeout)
}

func summarizeR5(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	evs, _ := bench.ReadCSV(filepath.Join(dir, "events.csv"))
	evTime := map[string]map[string]time.Time{}
	for _, e := range evs {
		if evTime[e["scenario"]] == nil {
			evTime[e["scenario"]] = map[string]time.Time{}
		}
		evTime[e["scenario"]][e["event"]] = e.T("ts")
	}
	label := map[string]string{"helios": "Helios mati", "exec": "RPC eksekusi diblokir", "consensus": "RPC konsensus diblokir", "internet": "Internet server putus",
		"exec0": "RPC eksekusi #0 diblokir (failover)", "exec1": "RPC eksekusi #1 diblokir (failover)",
		"cons0": "RPC konsensus #0 diblokir (failover)", "cons1": "RPC konsensus #1 diblokir (failover)"}

	var order []string
	seen := map[string]bool{}
	for _, r := range rs {
		if !seen[r["scenario"]] {
			seen[r["scenario"]] = true
			order = append(order, r["scenario"])
		}
	}

	t := bench.NewTable("Skenario", "Penerimaan turun ke 0 setelah (s)", "Reject saat gangguan", "Diterima selama gangguan", "Normal setelah pulih (s)", "Diterima sebelum gangguan")
	var tenderly string
	for _, sc := range order {
		auth := bench.Filter(rs, func(r bench.Record) bool { return r["scenario"] == sc && r["op"] == "auth" })
		sort.Slice(auth, func(i, j int) bool { return auth[i].T("ts").Before(auth[j].T("ts")) })
		out := bench.Filter(auth, func(r bench.Record) bool { return r["phase"] == "outage" })
		pre := bench.Filter(auth, func(r bench.Record) bool { return r["phase"] == "before" })

		dropAt := "tidak turun"
		i := len(out)
		for i > 0 && out[i-1]["outcome"] != bench.Accept {
			i--
		}
		if i < len(out) {
			dropAt = bench.S1(out[i].F("t_since_fault_s"))
		}
		rej := bench.Filter(out, func(r bench.Record) bool { return r["outcome"] != bench.Accept })

		normal := "tidak pulih"
		ev := evTime[sc]
		if !ev["recovered"].IsZero() && !ev["fault_end"].IsZero() {
			normal = bench.S1(ev["recovered"].Sub(ev["fault_end"]).Seconds())
		}
		accOut := bench.CountAccept(out)
		t.Add(label[sc], dropAt, countBy(rej, "reason"), bench.Ratio(accOut, len(out)), normal, bench.Ratio(bench.CountAccept(pre), len(pre)))

		if sc == "exec" {
			if len(out) > 0 && accOut == len(out) {
				tenderly = fmt.Sprintf("Saat RPC eksekusi diblokir, %d/%d login tetap diterima, jadi pengambilan hash blok tidak bergantung pada Tenderly selama gangguan ini.", accOut, len(out))
			} else {
				tenderly = fmt.Sprintf("Saat RPC eksekusi diblokir, penerimaan turun ke 0 setelah %s s (%d/%d diterima), jadi pengambilan hash blok bergantung pada RPC eksekusi (Tenderly).", dropAt, accOut, len(out))
			}
		}

		// Timeline: server cache age per login, coloured by outcome.
		var pts []bench.Point
		for _, r := range auth {
			p := bench.NaNPoint(r.F("t_since_fault_s"), r.F("cache_age_ms")/1000)
			p.Color = "#16a34a"
			if r["outcome"] != bench.Accept {
				p.Color = "#dc2626"
			}
			pts = append(pts, p)
		}
		ch := bench.Chart{
			Title:  "R5 " + label[sc],
			XLabel: "waktu sejak gangguan (s)", YLabel: "usia cache server (s)",
			Series: []bench.Series{{Name: "hijau diterima, merah ditolak", Points: pts}},
			VLines: []bench.VLine{{X: 0, Label: "gangguan", Color: "#dc2626"}},
		}
		if !ev["fault_end"].IsZero() && !ev["fault_start"].IsZero() {
			ch.VLines = append(ch.VLines, bench.VLine{X: ev["fault_end"].Sub(ev["fault_start"]).Seconds(), Label: "pulih", Color: "#16a34a"})
		}
		if err := ch.WriteSVG(filepath.Join(dir, "timeline_"+sc+".svg")); err != nil {
			return err
		}
	}

	var rep bench.Report
	rep.Header(header(dir, "R5 — Availability saat dependensi mati", rs, "7", "3",
		"lihat tabel: penerimaan saat gangguan dan waktu pulih per skenario"))
	rep.P("Satu login sah (akun baru) per interval blok. Batas usia cache server: %s ms. Gagal generasi di sisi klien dicatat sebagai `op=client_gen` dan tidak dihitung.",
		bench.EnvValue(dir, "Server http://wbotp-server-light:8080 batas usia cache (ms)"))
	rep.Table(t)
	if tenderly != "" {
		rep.P("**RPC eksekusi:** %s", tenderly)
	}
	rep.P("Gambar: `timeline_<skenario>.svg`.")
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}

var _ = strings.Join
