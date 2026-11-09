package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"andy-shi88/botp/internal/bench"
)

// R9 — OTP generation per client node. Iteration i of repetition r uses node
// (i−1 + r−1) mod N: every repetition visits every node equally often and the
// warm-up iterations land on different nodes each repetition. There is no
// failover, so a failure is attributed to the node that failed.
var r9Extra = []string{"operator", "http_status", "block_height", "warmup"}

func runR9(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r9", flag.ExitOnError)
	var cm common
	cm.register(fs, "mainnet")
	nodes := fs.String("nodes", "", "client RPC nodes (default: 10 mainnet nodes)")
	c := fs.Uint64("c", 3, "block offset (tip − c)")
	iterations := fs.Int("iterations", 110, "iterations per repetition (incl. warm-up)")
	warmup := fs.Int("warmup", 10, "warm-up iterations per repetition")
	reps := fs.Int("repetitions", 10, "repetitions")
	cooldown := fs.Duration("cooldown", 30*time.Second, "pause between repetitions")
	_ = fs.Parse(args)
	if err := cm.finish("R9"); err != nil {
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
	raw, err := bench.OpenRaw(cm.path("raw.csv"), r9Extra)
	if err != nil {
		return err
	}
	defer raw.Close()

	n := len(nodeList)
	for rep := 1; rep <= *reps && ctx.Err() == nil; rep++ {
		var ok []float64
		for i := 1; i <= *iterations && ctx.Err() == nil; i++ {
			idx := (i - 1 + rep - 1) % n
			secret := make([]byte, 32)
			_, _ = rand.Read(secret)
			g, err := bench.GenerateCode(ctx, pool.Clients[idx], *c, hex.EncodeToString(secret))
			row := bench.Row{RunID: cm.runID, Rep: rep, Iter: i, Op: "generate", Chain: cm.chain, Node: nodeList[idx],
				Outcome: bench.OK, LatencyMs: g.GenMs, TS: time.Now(),
				Extra: map[string]any{"operator": bench.Operator(nodeList[idx]), "block_height": g.Height, "warmup": i <= *warmup, "http_status": 200}}
			if err != nil {
				reason, status := bench.ErrReason(err)
				row.Outcome, row.Reason, row.LatencyMs = bench.Fail, reason, 0
				row.Extra["http_status"] = status
				row.Extra["block_height"] = ""
			} else if i > *warmup {
				ok = append(ok, g.GenMs)
			}
			raw.Write(row)
		}
		_ = raw.Flush()
		logf("rep %d/%d: median %s ms over %d successful iterations", rep, *reps, bench.Ms(bench.Median(ok)), len(ok))
		if rep < *reps {
			_ = sleepCtx(ctx, *cooldown)
		}
	}
	return raw.Flush()
}

func summarizeR9(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	byNode := map[string][]bench.Record{}
	var nodes []string
	for _, r := range rs {
		if _, ok := byNode[r["node"]]; !ok {
			nodes = append(nodes, r["node"])
		}
		byNode[r["node"]] = append(byNode[r["node"]], r)
	}
	okLat := func(rows []bench.Record) []float64 {
		return bench.Floats(bench.Filter(rows, func(r bench.Record) bool { return r["outcome"] == bench.OK && !r.B("warmup") }), "latency_ms")
	}
	sort.Slice(nodes, func(i, j int) bool {
		return bench.Median(okLat(byNode[nodes[i]])) < bench.Median(okLat(byNode[nodes[j]]))
	})

	rate := func(rows []bench.Record, pred func(bench.Record) bool) string {
		if len(rows) == 0 {
			return "–"
		}
		return fmt.Sprintf("%.2f%%", 100*float64(len(bench.Filter(rows, pred)))/float64(len(rows)))
	}
	is429 := func(r bench.Record) bool { return r["reason"] == "http_429" }
	isOther := func(r bench.Record) bool { return r["outcome"] == bench.Fail && r["reason"] != "http_429" }

	t := bench.NewTable("Node", "Operator", "n", "Median [95% CI] (ms)", "p95 (ms)", "HTTP 429 %", "Gagal lain %")
	var names []string
	var groups [][]float64
	ops := map[string]bool{}
	for _, nd := range nodes {
		rows := byNode[nd]
		lat := okLat(rows)
		op := rows[0]["operator"]
		ops[op] = true
		t.Add(bench.Host(nd), op, fmt.Sprint(len(lat)), bench.MedCI(lat), bench.Ms(bench.Quantile(lat, 0.95)), rate(rows, is429), rate(rows, isOther))
		names = append(names, bench.Host(nd))
		groups = append(groups, lat)
	}
	all := okLat(rs)
	t.Add("**Total**", fmt.Sprintf("%d operator", len(ops)), fmt.Sprint(len(all)), bench.MedCI(all), bench.Ms(bench.Quantile(all, 0.95)), rate(rs, is429), rate(rs, isOther))
	if err := bench.BoxPlot(filepath.Join(dir, "per_node_boxplot.svg"), "R9 latensi generasi per node (urut median)", "latensi (ms, log)", names, groups); err != nil {
		return err
	}

	// Rotation check: does every repetition visit every node equally?
	perRep := map[int]map[string]int{}
	for _, r := range bench.Filter(rs, func(r bench.Record) bool { return !r.B("warmup") }) {
		if perRep[r.I("rep")] == nil {
			perRep[r.I("rep")] = map[string]int{}
		}
		perRep[r.I("rep")][r["node"]]++
	}
	balanced := true
	for _, m := range perRep {
		lo, hi := 1<<30, 0
		for _, nd := range nodes {
			lo, hi = min(lo, m[nd]), max(hi, m[nd])
		}
		if hi-lo > 1 {
			balanced = false
		}
	}
	warm := len(bench.Filter(rs, func(r bench.Record) bool { return r.B("warmup") && r.I("rep") == 1 }))
	var opList []string
	for o := range ops {
		opList = append(opList, o)
	}
	sort.Strings(opList)

	var rep bench.Report
	rep.Header(header(dir, "R9 — Generasi per node", rs, "–", "3", fmt.Sprintf("%d node dari %d operator; median total %s ms", len(nodes), len(ops), bench.Ms(bench.Median(all)))))
	rep.Table(t)
	rep.P("**Desain giliran:** iterasi i pada repetisi r memakai node (i − 1 + r − 1) mod %d, tanpa failover. Setiap repetisi mencampur semua node; pembagian iterasi terukur per node per repetisi %s. Warm-up (%d iterasi pertama, dibuang) jatuh ke node berbeda tiap repetisi.",
		len(nodes), map[bool]string{true: "seimbang (selisih ≤ 1)", false: "TIDAK seimbang"}[balanced], warm)
	rep.P("**Operator unik:** %d (%s). Persentase 429 dan gagal lain dihitung dari semua permintaan ke node tersebut, termasuk warm-up.", len(ops), strings.Join(opList, ", "))
	rep.P("Gambar: `per_node_boxplot.svg` (kotak Q1–Q3, garis merah median, whisker p5–p95).")
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}
