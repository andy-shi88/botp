package main

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R6 — code lifetime on a real chain. The replay check is switched off for this
// run only, then each code is resent every second until it is rejected. The
// lifetime of a code is the time from generation to its first rejection.
var r6Extra = []string{"code_id", "block_height", "t_since_gen_s", "tip_server", "account_id"}

func runR6(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r6", flag.ExitOnError)
	var cm common
	cm.register(fs, "mainnet")
	serverURL := fs.String("server", "http://wbotp-server-light:8080", "auth server on Helios")
	nodes := fs.String("nodes", "", "client RPC nodes")
	c := fs.Uint64("c", 3, "client offset c")
	codes := fs.Int("codes", 100, "number of codes")
	parallel := fs.Int("parallel", 10, "codes tracked at once")
	resend := fs.Duration("resend", time.Second, "resend interval")
	maxLife := fs.Duration("max", 150*time.Second, "stop resending a code after this")
	_ = fs.Parse(args)
	if err := cm.finish("R6"); err != nil {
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
	srv := bench.NewServer(*serverURL, nil)
	if _, err := srv.WaitReady(ctx, 1, 15*time.Minute); err != nil {
		return err
	}
	if err := srv.WaitPastFloor(ctx, *c, 5*time.Minute); err != nil {
		return err
	}
	if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{ReplayCheck: bench.BoolP(false)}); err != nil {
		return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
	}
	defer srv.SetConfig(context.Background(), bench.RuntimeConfig{ReplayCheck: bench.BoolP(true)})

	raw, err := bench.OpenRaw(cm.path("raw.csv"), r6Extra)
	if err != nil {
		return err
	}
	defer raw.Close()

	jobs := make(chan int)
	var wg sync.WaitGroup
	for wk := 0; wk < *parallel; wk++ {
		wg.Add(1)
		go func(wk int) {
			defer wg.Done()
			// Spread the trackers over one block so codes start at different phases.
			_ = sleepCtx(ctx, 12*time.Second*time.Duration(wk)/time.Duration(*parallel))
			for id := range jobs {
				acct := bench.NewAccount(cm.master, "r6")
				g, _, err := pool.GenerateWithFailover(ctx, id%len(pool.URLs), *c, acct.Secret)
				if err != nil {
					logf("code %d: generation failed: %v", id, err)
					continue
				}
				for k := 1; ctx.Err() == nil; k++ {
					v, verr := srv.Verify(ctx, acct.ID, g.Code)
					row := bench.Row{RunID: cm.runID, Rep: 1, Iter: k, Op: "resend", Chain: cm.chain, Node: bench.Host(g.Node),
						Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
						Extra: map[string]any{"code_id": id, "block_height": g.Height, "t_since_gen_s": v.Sent.Sub(g.Done).Seconds(),
							"tip_server": v.Tip, "account_id": acct.ID}}
					if verr != nil {
						row.Outcome = bench.Reject
						row.Reason, _ = bench.ErrReason(verr)
					}
					raw.Write(row)
					if !v.Valid || time.Since(g.Done) > *maxLife {
						if id%10 == 0 {
							logf("code %d: rejected after %.1fs (%s)", id, v.Sent.Sub(g.Done).Seconds(), v.Reason)
						}
						break
					}
					_ = sleepCtx(ctx, *resend-time.Since(v.Sent))
				}
			}
		}(wk)
	}
	for i := 1; i <= *codes && ctx.Err() == nil; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return raw.Flush()
}

func summarizeR6(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	byCode := map[int][]bench.Record{}
	for _, r := range rs {
		byCode[r.I("code_id")] = append(byCode[r.I("code_id")], r)
	}
	var life []float64
	firstOK, notEnded := 0, 0
	reasons := []bench.Record{}
	for _, rows := range byCode {
		sort.Slice(rows, func(i, j int) bool { return rows[i].I("iter") < rows[j].I("iter") })
		if rows[0]["outcome"] == bench.Accept {
			firstOK++
		}
		last := rows[len(rows)-1]
		if last["outcome"] == bench.Accept {
			notEnded++
			continue
		}
		reasons = append(reasons, last)
		if rows[0]["outcome"] == bench.Accept {
			life = append(life, last.F("t_since_gen_s"))
		}
	}
	t := bench.NewTable("n kode", "Median (s)", "Min", "Q1", "Q3", "Maks", "Prediksi")
	t.Add(fmt.Sprint(len(life)), bench.S1(bench.Median(life)), bench.S1(bench.Min(life)), bench.S1(bench.Quantile(life, 0.25)),
		bench.S1(bench.Quantile(life, 0.75)), bench.S1(bench.Max(life)), "≈36–48 s")
	if err := bench.Histogram(filepath.Join(dir, "lifetime_hist.svg"), "R6 masa berlaku kode", "masa berlaku (s), bin 2 s", life, 2); err != nil {
		return err
	}
	med := bench.Median(life)
	ok := len(life) > 0 && med >= 36-12 && med <= 48+12
	var rep bench.Report
	rep.Header(header(dir, "R6 — Masa berlaku kode", rs, "7", "3",
		verdict(ok, fmt.Sprintf("median %.1f s di luar 36–48 s ± 12 s", med))))
	rep.P("Cek replay dinonaktifkan khusus uji ini. Masa berlaku = waktu dari generasi sampai penolakan pertama (resolusi %s).", "1 s")
	rep.Table(t)
	rep.P("Diterima pada kiriman pertama: %s. Kode yang belum ditolak saat batas waktu: %d. Alasan penolakan akhir: %s.",
		bench.Ratio(firstOK, len(byCode)), notEnded, countBy(reasons, "reason"))
	rep.P("Gambar: `lifetime_hist.svg`.")
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}
