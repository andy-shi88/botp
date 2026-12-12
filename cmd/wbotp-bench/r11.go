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
	"andy-shi88/botp/services"
)

// R11 — lifecycle of the consumed state (anvil). One invocation runs one
// condition (backend × startup floor × Redis durability), set by the shell
// script through the server environment; -cond only labels the rows.
//
//	restart            accept, SIGKILL + start the server, resubmit the same code;
//	                   then count the blocks until a fresh code is accepted again
//	store_restart      (redis) accept, SIGKILL + start Redis, resubmit
//	rollback_restart   (redis) accept, restore the pre-accept value (backup
//	                   restore), restart the server, resubmit
//	rollback_live      (redis) accept, restore the pre-accept value without a
//	                   restart, resubmit (a store that loses an acknowledged write)
//	replica_concurrent (redis, two servers) K identical requests split across
//	                   both replicas; expect exactly one accept
//	replica_seq        (redis, two servers) accept on one replica, resubmit on
//	                   the other
var r11Extra = []string{"cond", "test", "trial", "step", "server", "block_height", "blocks_needed", "accepts", "requests", "account_id"}

func runR11(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r11", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	cond := fs.String("cond", "", "condition label (e.g. memory-nofloor)")
	s1URL := fs.String("server", "http://wbotp-server:8080", "auth server")
	s2URL := fs.String("server2", "http://wbotp-server2:8080", "second replica (replica tests)")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC")
	redisAddr := fs.String("redis", "wbotp-redis:6379", "Redis (redis tests)")
	c := fs.Uint64("c", 3, "client offset c")
	trials := fs.Int("trials", 20, "trials per test")
	conc := fs.Int("concurrency", 100, "requests per replica_concurrent trial")
	tests := fs.String("tests", "restart", "tests to run")
	_ = fs.Parse(args)
	if err := cm.finish("R11"); err != nil {
		return err
	}
	if *cond == "" {
		return fmt.Errorf("-cond is required")
	}
	s1 := bench.NewServer(*s1URL, bench.NewHTTPClient(30*time.Second, *conc+16))
	anvil, err := bench.DialAnvil(*anvilURL)
	if err != nil {
		return err
	}
	_ = anvil.SetIntervalMining(ctx, 0)
	dock := bench.NewDocker("/var/run/docker.sock")
	raw, err := bench.OpenRaw(cm.path("raw.csv"), r11Extra)
	if err != nil {
		return err
	}
	defer raw.Close()

	var s2 *bench.Server
	var store *services.RedisStore
	want := map[string]bool{}
	for _, t := range splitList(*tests) {
		want[t] = true
	}
	if want["replica_concurrent"] || want["replica_seq"] {
		s2 = bench.NewServer(*s2URL, bench.NewHTTPClient(30*time.Second, *conc+16))
	}
	if want["store_restart"] || want["rollback_restart"] || want["rollback_live"] {
		if store, err = services.NewRedisStore(*redisAddr, 4); err != nil {
			return err
		}
	}

	refreshAll := func() error {
		for _, s := range []*bench.Server{s1, s2} {
			if s == nil {
				continue
			}
			if _, err := s.Refresh(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	// newCode mines fresh blocks, refreshes the servers and signs tip−c.
	newCode := func(acct bench.Account, mine int) (uint64, string, error) {
		if err := anvil.Mine(ctx, mine); err != nil {
			return 0, "", err
		}
		if err := refreshAll(); err != nil {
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
	write := func(test string, trial int, step, server string, acct string, h uint64, v bench.VerifyResult, verr error, extra map[string]any) {
		r := bench.Row{RunID: cm.runID, Rep: 1, Iter: trial, Op: test, Chain: cm.chain, Node: "anvil",
			Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
			Extra: map[string]any{"cond": *cond, "test": test, "trial": trial, "step": step, "server": server,
				"block_height": h, "account_id": acct}}
		if verr != nil {
			r.Outcome, r.Reason = bench.Reject, "error"
		}
		for k, x := range extra {
			r.Extra[k] = x
		}
		raw.Write(r)
	}
	// verifyRetry resubmits while the server answers "error" (store reconnecting).
	verifyRetry := func(s *bench.Server, acct, code string) (bench.VerifyResult, error) {
		var v bench.VerifyResult
		var err error
		for i := 0; i < 20; i++ {
			v, err = s.Verify(ctx, acct, code)
			if err == nil && v.Reason != services.ReasonError && v.Reason != services.ReasonStaleCache {
				return v, nil
			}
			_ = sleepCtx(ctx, 500*time.Millisecond)
		}
		return v, err
	}
	restartServer := func(name string, s *bench.Server) error {
		if err := dock.Kill(ctx, name); err != nil {
			return err
		}
		_ = sleepCtx(ctx, 500*time.Millisecond)
		if err := dock.Start(ctx, name); err != nil {
			return err
		}
		_, err := s.WaitReady(ctx, 7, 2*time.Minute)
		return err
	}

	if want["restart"] {
		logf("[%s] restart x%d", *cond, *trials)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			acct := bench.NewAccount(cm.master, "r11r")
			h, code, err := newCode(acct, 10)
			if err != nil {
				return err
			}
			v, verr := s1.Verify(ctx, acct.ID, code)
			write("restart", t, "accept", "s1", acct.ID, h, v, verr, nil)
			if err := restartServer("wbotp-server", s1); err != nil {
				return err
			}
			v, verr = verifyRetry(s1, acct.ID, code)
			write("restart", t, "resubmit_after_restart", "s1", acct.ID, h, v, verr, nil)
			// Availability: blocks until a fresh code (fresh account) is accepted.
			for n := 0; n <= 10 && ctx.Err() == nil; n++ {
				a2 := bench.NewAccount(cm.master, "r11a")
				mine := 0
				if n > 0 {
					mine = 1
				}
				h2, code2, err := newCode(a2, mine)
				if err != nil {
					return err
				}
				v2, verr2 := s1.Verify(ctx, a2.ID, code2)
				if v2.Valid || n == 10 {
					write("restart", t, "first_fresh_accept", "s1", a2.ID, h2, v2, verr2, map[string]any{"blocks_needed": n})
					break
				}
			}
		}
	}

	if want["store_restart"] {
		logf("[%s] store_restart x%d", *cond, *trials)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			acct := bench.NewAccount(cm.master, "r11s")
			h, code, err := newCode(acct, 10)
			if err != nil {
				return err
			}
			v, verr := s1.Verify(ctx, acct.ID, code)
			write("store_restart", t, "accept", "s1", acct.ID, h, v, verr, nil)
			if err := dock.Kill(ctx, "wbotp-redis"); err != nil {
				return err
			}
			_ = sleepCtx(ctx, 500*time.Millisecond)
			if err := dock.Start(ctx, "wbotp-redis"); err != nil {
				return err
			}
			v, verr = verifyRetry(s1, acct.ID, code)
			write("store_restart", t, "resubmit_after_store_restart", "s1", acct.ID, h, v, verr, nil)
		}
	}

	rollback := func(test string, restart bool) error {
		logf("[%s] %s x%d", *cond, test, *trials)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			acct := bench.NewAccount(cm.master, "r11b")
			h, code, err := newCode(acct, 10)
			if err != nil {
				return err
			}
			var old uint64
			err = retryStore(ctx, func() error { var e error; old, e = store.Last(ctx, acct.ID); return e })
			if err != nil {
				return err
			}
			v, verr := s1.Verify(ctx, acct.ID, code)
			write(test, t, "accept", "s1", acct.ID, h, v, verr, nil)
			if err := retryStore(ctx, func() error { return store.Set(ctx, acct.ID, old) }); err != nil {
				return err
			}
			if restart {
				if err := restartServer("wbotp-server", s1); err != nil {
					return err
				}
			}
			v, verr = verifyRetry(s1, acct.ID, code)
			write(test, t, "resubmit_after_rollback", "s1", acct.ID, h, v, verr, nil)
		}
		return nil
	}
	if want["rollback_restart"] {
		if err := rollback("rollback_restart", true); err != nil {
			return err
		}
	}
	if want["rollback_live"] {
		if err := rollback("rollback_live", false); err != nil {
			return err
		}
	}

	if want["replica_concurrent"] {
		logf("[%s] replica_concurrent x%d (%d requests over 2 replicas)", *cond, *trials, *conc)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			acct := bench.NewAccount(cm.master, "r11c")
			h, code, err := newCode(acct, 10)
			if err != nil {
				return err
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			res := make([]bench.VerifyResult, *conc)
			errs := make([]error, *conc)
			for i := 0; i < *conc; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					s := s1
					if i%2 == 1 {
						s = s2
					}
					<-start
					res[i], errs[i] = s.Verify(ctx, acct.ID, code)
				}(i)
			}
			close(start)
			wg.Wait()
			acc := 0
			reasons := map[string]int{}
			for i := range res {
				if errs[i] == nil && res[i].Valid {
					acc++
				} else {
					reasons[res[i].Reason]++
				}
			}
			outcome := bench.Accept
			if acc != 1 {
				outcome = bench.Reject
			}
			raw.Write(bench.Row{RunID: cm.runID, Rep: 1, Iter: t, Op: "replica_concurrent", Chain: cm.chain, Node: "anvil",
				Outcome: outcome, Reason: fmt.Sprint(reasons), TS: time.Now(),
				Extra: map[string]any{"cond": *cond, "test": "replica_concurrent", "trial": t, "step": "burst", "server": "s1+s2",
					"block_height": h, "accepts": acc, "requests": *conc, "account_id": acct.ID}})
		}
	}

	if want["replica_seq"] {
		logf("[%s] replica_seq x%d", *cond, *trials)
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			acct := bench.NewAccount(cm.master, "r11q")
			h, code, err := newCode(acct, 10)
			if err != nil {
				return err
			}
			v, verr := s1.Verify(ctx, acct.ID, code)
			write("replica_seq", t, "accept", "s1", acct.ID, h, v, verr, nil)
			v, verr = s2.Verify(ctx, acct.ID, code)
			write("replica_seq", t, "resubmit_other_replica", "s2", acct.ID, h, v, verr, nil)
		}
	}
	return raw.Flush()
}

// retryStore retries a Redis call: pooled connections die when Redis restarts.
func retryStore(ctx context.Context, f func() error) error {
	var err error
	for i := 0; i < 10; i++ {
		if err = f(); err == nil {
			return nil
		}
		_ = sleepCtx(ctx, 500*time.Millisecond)
	}
	return err
}

func summarizeR11(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	condSet, condOrder := map[string]bool{}, []string{}
	for _, r := range rs {
		if !condSet[r["cond"]] {
			condSet[r["cond"]] = true
			condOrder = append(condOrder, r["cond"])
		}
	}
	tests := []struct{ test, step, label, expect string }{
		{"restart", "resubmit_after_restart", "Kirim ulang sesudah server di-kill dan start", "ditolak"},
		{"store_restart", "resubmit_after_store_restart", "Kirim ulang sesudah Redis di-kill dan start", "ditolak"},
		{"rollback_restart", "resubmit_after_rollback", "Kirim ulang sesudah store di-rollback + restart server", "ditolak"},
		{"rollback_live", "resubmit_after_rollback", "Kirim ulang sesudah store di-rollback tanpa restart", "(batasan) diterima"},
		{"replica_seq", "resubmit_other_replica", "Kirim ulang ke replika lain", "ditolak"},
	}
	t := bench.NewTable("Kondisi", "Uji", "Accept awal", "Kirim ulang diterima", "Alasan penolakan", "Harapan")
	for _, cnd := range condOrder {
		for _, tc := range tests {
			pre := bench.Filter(rs, func(r bench.Record) bool { return r["cond"] == cnd && r["test"] == tc.test && r["step"] == "accept" })
			post := bench.Filter(rs, func(r bench.Record) bool { return r["cond"] == cnd && r["test"] == tc.test && r["step"] == tc.step })
			if len(post) == 0 {
				continue
			}
			rej := bench.Filter(post, func(r bench.Record) bool { return r["outcome"] != bench.Accept })
			t.Add(cnd, tc.label, bench.Ratio(bench.CountAccept(pre), len(pre)), bench.Ratio(bench.CountAccept(post), len(post)),
				countBy(rej, "reason"), tc.expect)
		}
	}
	avail := bench.NewTable("Kondisi", "Blok sampai kode baru diterima sesudah restart (median, min–maks)", "n")
	for _, cnd := range condOrder {
		sel := bench.Filter(rs, func(r bench.Record) bool { return r["cond"] == cnd && r["step"] == "first_fresh_accept" })
		if len(sel) == 0 {
			continue
		}
		xs := bench.Floats(sel, "blocks_needed")
		sort.Float64s(xs)
		avail.Add(cnd, fmt.Sprintf("%.0f (%.0f–%.0f)", bench.Median(xs), bench.Min(xs), bench.Max(xs)), fmt.Sprint(len(xs)))
	}
	conc := bench.NewTable("Kondisi", "Trial", "Tepat satu accept", "Total accept")
	for _, cnd := range condOrder {
		sel := bench.Filter(rs, func(r bench.Record) bool { return r["cond"] == cnd && r["test"] == "replica_concurrent" })
		if len(sel) == 0 {
			continue
		}
		one, total := 0, 0
		for _, r := range sel {
			if r.I("accepts") == 1 {
				one++
			}
			total += r.I("accepts")
		}
		conc.Add(cnd, fmt.Sprint(len(sel)), bench.Ratio(one, len(sel)), fmt.Sprint(total))
	}
	var rep bench.Report
	rep.Header(header(dir, "R11 — Siklus hidup consumed-state", rs, "7", "3", "lihat tabel"))
	rep.P("Kondisi: backend (memory/redis), startup floor (floor/nofloor), dan durabilitas Redis (AOF appendfsync always / tanpa AOF). Setiap trial memakai akun baru dan blok baru.")
	rep.Table(t)
	rep.H2("Ketersediaan sesudah restart")
	rep.P("Jumlah blok yang harus ditambang sesudah restart sampai kode baru (akun baru, tip−c) diterima. Dengan floor, harapan c + 1 = 4 blok.")
	rep.Table(avail)
	rep.H2("Permintaan konkuren lintas dua replika")
	rep.Table(conc)
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}
