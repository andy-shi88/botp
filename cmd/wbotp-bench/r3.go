package main

import (
	"context"
	"flag"
	"fmt"
	mrand "math/rand/v2"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R3 — block-offset tolerance (to-run.md R3), on anvil.
//
// For each trial: mine a block, refresh the server cache at tip T and keep it
// frozen; for δ > 0 mine δ more blocks without refreshing; the client signs
// ℓ = T + δ − c. Server accepts iff T − w + 1 ≤ ℓ ≤ T, i.e. −(w−1−c) ≤ δ ≤ c.
var r3Extra = []string{"w", "c", "delta", "tip_server", "block_used", "account_id", "expected", "collision"}

func cFor(w int, mode string, fixed int) int {
	switch mode {
	case "fixed":
		return fixed
	case "ceil":
		return w / 2 // ⌈(w−1)/2⌉
	default:
		return (w - 1) / 2 // ⌊(w−1)/2⌋
	}
}

func runR3(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r3", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	serverURL := fs.String("server", "http://wbotp-server:8080", "auth server")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC")
	windows := fs.String("windows", "7,3,5,6,8,9", "w values to sweep")
	deltas := fs.String("deltas", "-4..4", "δ values")
	trials := fs.Int("trials", 100, "trials per (w, δ)")
	cMode := fs.String("c-mode", "floor", "client offset per w: floor (⌊(w−1)/2⌋), ceil (⌈(w−1)/2⌉) or fixed")
	cFixed := fs.Int("c", 3, "c when -c-mode=fixed")
	_ = fs.Parse(args)
	if err := cm.finish("R3"); err != nil {
		return err
	}
	ws, err := parseInts(*windows)
	if err != nil {
		return err
	}
	ds, err := parseInts(*deltas)
	if err != nil {
		return err
	}

	srv := bench.NewServer(*serverURL, nil)
	anvil, err := bench.DialAnvil(*anvilURL)
	if err != nil {
		return err
	}
	_ = anvil.SetIntervalMining(ctx, 0)
	if err := anvil.Mine(ctx, 20); err != nil {
		return err
	}
	defer srv.SetConfig(context.Background(), bench.RuntimeConfig{
		Window: bench.IntP(7), Frozen: bench.BoolP(false), MaxCacheAgeMs: bench.Int64P(36000), MaxBlockAgeMs: bench.Int64P(120000),
	})

	raw, err := bench.OpenRaw(cm.path("raw.csv"), r3Extra)
	if err != nil {
		return err
	}
	defer raw.Close()

	for _, w := range ws {
		c := cFor(w, *cMode, *cFixed)
		if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{
			Window: bench.IntP(w), Frozen: bench.BoolP(true), MaxCacheAgeMs: bench.Int64P(0), MaxBlockAgeMs: bench.Int64P(0), ReplayCheck: bench.BoolP(true),
		}); err != nil {
			return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
		}
		logf("w=%d c=%d: predicted tolerance δ ∈ [%d, +%d]", w, c, -(w - 1 - c), c)
		accepted := map[int]int{}
		for t := 1; t <= *trials && ctx.Err() == nil; t++ {
			order := append([]int{}, ds...)
			mrand.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
			for _, d := range order {
				if err := anvil.Mine(ctx, 1); err != nil {
					return err
				}
				res, err := srv.Refresh(ctx)
				if err != nil {
					return err
				}
				blocks, err := srv.Blocks(ctx)
				if err != nil {
					return err
				}
				T := int(res.Tip)
				if d > 0 {
					if err := anvil.Mine(ctx, d); err != nil {
						return err
					}
				}
				l := T + d - c
				if l < 0 {
					continue
				}
				hash, err := anvil.HashAt(ctx, uint64(l))
				if err != nil {
					return err
				}
				acct := bench.NewAccount(cm.master, "r3")
				code := acct.Code(hash)
				collision := false
				for _, b := range blocks.Blocks {
					if int(b.Height) != l && acct.Code(b.Hash) == code {
						collision = true
					}
				}
				expected := bench.Reject
				if l >= T-w+1 && l <= T {
					expected = bench.Accept
				}
				v, verr := srv.Verify(ctx, acct.ID, code)
				r := bench.Row{
					RunID: cm.runID, Rep: 1, Iter: t, Op: "verify", Chain: cm.chain, Node: "anvil",
					Outcome: v.Outcome(), Reason: v.Reason, LatencyMs: v.RoundTripMs, TS: v.Sent,
					Extra: map[string]any{"w": w, "c": c, "delta": d, "tip_server": T, "block_used": l,
						"account_id": acct.ID, "expected": expected, "collision": collision},
				}
				if verr != nil {
					r.Outcome, r.Reason = bench.Reject, "error"
				}
				raw.Write(r)
				if v.Valid {
					accepted[d]++
				}
			}
		}
		var parts []string
		for _, d := range ds {
			parts = append(parts, fmt.Sprintf("%+d:%d", d, accepted[d]))
		}
		logf("  accepted per δ: %s", strings.Join(parts, " "))
	}
	return raw.Flush()
}

func summarizeR3(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	type key struct{ w, d int }
	acc, tot := map[key]int{}, map[key]int{}
	cOf := map[int]int{}
	wSet, dSet := map[int]bool{}, map[int]bool{}
	var anomalies []string
	for _, r := range rs {
		k := key{r.I("w"), r.I("delta")}
		tot[k]++
		if r["outcome"] == bench.Accept {
			acc[k]++
		}
		cOf[k.w] = r.I("c")
		wSet[k.w], dSet[k.d] = true, true
		if r["outcome"] != r["expected"] {
			anomalies = append(anomalies, fmt.Sprintf("- w=%d δ=%+d blok %s akun %s: %s (harapan %s), collision=%s, reason=%s, ts %s",
				k.w, k.d, r["block_used"], r["account_id"], r["outcome"], r["expected"], yesNo(r.B("collision")), r["reason"], r["ts"]))
		}
	}
	ws := sortedKeys(wSet)
	ds := sortedKeys(dSet)

	head := []string{"δ"}
	for _, w := range ws {
		head = append(head, fmt.Sprintf("w=%d (c=%d)", w, cOf[w]))
	}
	mt := bench.NewTable(head...)
	for _, d := range ds {
		row := []string{fmt.Sprintf("%+d", d)}
		for _, w := range ws {
			k := key{w, d}
			if tot[k] == 0 {
				row = append(row, "–")
				continue
			}
			row = append(row, fmt.Sprintf("%d/%d", acc[k], tot[k]))
		}
		mt.Add(row...)
	}

	tt := bench.NewTable("w", "c", "Rentang diterima (terukur, ≥50%)", "Prediksi [−(w−1−c), +c]", "Cocok")
	allOK := true
	var bad []string
	for _, w := range ws {
		c := cOf[w]
		lo, hi := 1<<30, -(1 << 30)
		for _, d := range ds {
			k := key{w, d}
			if tot[k] > 0 && 2*acc[k] >= tot[k] {
				lo, hi = min(lo, d), max(hi, d)
			}
		}
		pLo, pHi := -(w - 1 - c), c
		// The sweep only covers ds; clip the prediction to it for comparison.
		cpLo, cpHi := max(pLo, ds[0]), min(pHi, ds[len(ds)-1])
		ok := lo == cpLo && hi == cpHi
		measured := "tidak ada"
		if lo <= hi {
			measured = fmt.Sprintf("%+d…%+d", lo, hi)
		}
		if !ok {
			allOK = false
			bad = append(bad, fmt.Sprintf("w=%d", w))
		}
		tt.Add(fmt.Sprint(w), fmt.Sprint(c), measured, fmt.Sprintf("%+d…%+d", pLo, pHi), mark(ok))
	}

	var rep bench.Report
	wList := make([]string, len(ws))
	cList := make([]string, len(ws))
	for i, w := range ws {
		wList[i], cList[i] = fmt.Sprint(w), fmt.Sprint(cOf[w])
	}
	rep.Header(header(dir, "R3 — Toleransi offset blok", rs, strings.Join(wList, ", "), strings.Join(cList, ", ")+" (per w)",
		verdict(allOK, "rentang tidak cocok untuk "+strings.Join(bad, ", "))))
	rep.P("δ = tip_klien − tip_server. Isi sel: diterima/percobaan. Cache dibekukan pada tip T; klien menandatangani ℓ = T + δ − c.")
	rep.Table(mt)
	rep.Table(tt)
	rep.P("Penerimaan di luar prediksi: %d kasus (rincian di notes.md).", len(anomalies))
	if len(anomalies) > 0 {
		if err := bench.UpsertAutoBlock(filepath.Join(dir, "notes.md"), "R3-anomalies",
			"Kasus R3 di luar prediksi:\n"+strings.Join(anomalies, "\n")); err != nil {
			return err
		}
	}
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}

func sortedKeys(m map[int]bool) []int {
	var out []int
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

func yesNo(b bool) string {
	if b {
		return "ya"
	}
	return "tidak"
}

var _ = time.Now
