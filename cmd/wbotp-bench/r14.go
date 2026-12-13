package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"andy-shi88/botp/internal/bench"

	"github.com/ethereum/go-ethereum/ethclient"
)

// R14 — faults of the client's block source (ScienceDirect review, 4), against
// anvil with 12-s blocks. The client runs its normal generation code
// (bench.GenerateCode: tip, then block tip-c, 15-s timeout), but reads the
// chain through a faulty JSON-RPC source that runs inside this process:
//
//	healthy       forwards every call (control)
//	refused       nothing listens on the port
//	503           answers every call with HTTP 503
//	hang          accepts the request and never answers
//	lag-k         serves a consistent chain that ends k blocks below the tip
//	slow-d        holds every answer back for d seconds (the data is read first)
//	split-k       load-balanced source: the tip comes from a current backend,
//	              the block from one that is k blocks behind
//	wronghash     right tip, but block tip-c is a different block (altered
//	              extraData), as from a source on another fork
//
// When the source fails or the code is rejected, the client switches once to a
// healthy source with the same account (op "switch"). The server is untouched.
var r14Extra = []string{"condition", "fault", "param", "trial", "account_id", "tip_real", "tip_client",
	"height", "tip_server", "offset", "gen_ms", "total_ms"}

type r14Source struct {
	fault string
	param int
	up    string
	hc    *http.Client
}

func (s *r14Source) name() string {
	switch s.fault {
	case "lag", "split", "slow":
		return fmt.Sprintf("%s-%d", s.fault, s.param)
	}
	return s.fault
}

// call forwards one JSON-RPC request to anvil.
func (s *r14Source) call(ctx context.Context, id json.RawMessage, method string, params []any) (map[string]json.RawMessage, error) {
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.up, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var out map[string]json.RawMessage
	return out, json.NewDecoder(res.Body).Decode(&out)
}

func (s *r14Source) tip(ctx context.Context) (uint64, error) {
	out, err := s.call(ctx, json.RawMessage("1"), "eth_blockNumber", nil)
	if err != nil {
		return 0, err
	}
	var h string
	if err := json.Unmarshal(out["result"], &h); err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimPrefix(h, "0x"), 16, 64)
}

func (s *r14Source) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	switch s.fault {
	case "503":
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	case "hang":
		<-r.Context().Done()
		return
	}
	var q struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params []any           `json:"params"`
	}
	if err := json.Unmarshal(body, &q); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	latest, isBlock := false, q.Method == "eth_getBlockByNumber" && len(q.Params) > 0
	if isBlock {
		latest = q.Params[0] == "latest"
	}
	fail := func(err error) { http.Error(w, err.Error(), http.StatusBadGateway) }
	missing := false
	if isBlock && (s.fault == "lag" || s.fault == "split") {
		tip, err := s.tip(r.Context())
		if err != nil {
			fail(err)
			return
		}
		end := tip - uint64(s.param)
		if latest {
			if s.fault == "lag" {
				q.Params[0] = fmt.Sprintf("0x%x", end)
			}
		} else if h, ok := q.Params[0].(string); ok {
			n, _ := strconv.ParseUint(strings.TrimPrefix(h, "0x"), 16, 64)
			missing = n > end // that backend does not have the block yet
		}
	}
	out, err := s.call(r.Context(), q.ID, q.Method, q.Params)
	if err != nil {
		fail(err)
		return
	}
	if missing {
		out["result"] = json.RawMessage("null")
	}
	if s.fault == "wronghash" && isBlock && !latest {
		var blk map[string]any
		if err := json.Unmarshal(out["result"], &blk); err != nil {
			fail(err)
			return
		}
		blk["extraData"] = "0x" + bench.RandHex(16)
		b, _ := json.Marshal(blk)
		out["result"] = b
	}
	if s.fault == "slow" {
		if sleepCtx(r.Context(), time.Duration(s.param)*time.Second) != nil {
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func runR14(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("r14", flag.ExitOnError)
	var cm common
	cm.register(fs, "anvil")
	serverURL := fs.String("server", "http://wbotp-server:8080", "auth server")
	anvilURL := fs.String("anvil", "http://wbotp-anvil:8545", "anvil RPC")
	c := fs.Uint64("c", 3, "WB-OTP client offset c")
	blockTime := fs.Int("block-time", 12, "anvil interval mining (s)")
	trials := fs.Int("trials", 100, "trials per condition")
	spacing := fs.Duration("spacing", 310*time.Millisecond, "time between trial starts")
	lags := fs.String("lags", "1..8", "lag-k values (blocks)")
	splits := fs.String("splits", "1..5", "split-k values (blocks)")
	slows := fs.String("slows", "1,3,6,8", "slow-d values (s per call)")
	_ = fs.Parse(args)
	if err := cm.finish("R14"); err != nil {
		return err
	}
	srv := bench.NewServer(*serverURL, nil)
	anvil, err := bench.DialAnvil(*anvilURL)
	if err != nil {
		return err
	}
	raw, err := bench.OpenRaw(cm.path("raw.csv"), r14Extra)
	if err != nil {
		return err
	}
	defer raw.Close()
	off := bench.Limit{}
	if _, err := srv.SetConfig(ctx, bench.RuntimeConfig{Window: bench.IntP(7), Frozen: bench.BoolP(false),
		ReplayCheck: bench.BoolP(true), ClockOffsetMs: bench.Int64P(0), MaxBlockAgeMs: bench.Int64P(120000),
		MaxClockSkewMs: bench.Int64P(15000), Limiter: &off}); err != nil {
		return fmt.Errorf("server admin API (ADMIN_API=1?): %w", err)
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
	// lag-8 signs block tip-8-c, so wait until that block exists.
	for {
		t, err := anvil.Tip(ctx)
		if err != nil {
			return err
		}
		if t.Number.Uint64() >= 15 {
			break
		}
		if err := sleepCtx(ctx, time.Second); err != nil {
			return err
		}
	}

	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	type cond struct {
		src *r14Source
		cl  *ethclient.Client
	}
	var conds []cond
	add := func(fault string, param int) error {
		s := &r14Source{fault: fault, param: param, up: *anvilURL, hc: hc}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		if fault == "refused" {
			ln.Close() // the port stays closed
		} else {
			go http.Serve(ln, s)
		}
		cl, err := ethclient.Dial("http://" + ln.Addr().String())
		if err != nil {
			return err
		}
		conds = append(conds, cond{s, cl})
		return nil
	}
	for _, f := range []string{"healthy", "refused", "503", "hang", "wronghash"} {
		if err := add(f, 0); err != nil {
			return err
		}
	}
	for _, p := range []struct{ fault, list string }{{"lag", *lags}, {"split", *splits}, {"slow", *slows}} {
		ks, err := parseInts(p.list)
		if err != nil {
			return err
		}
		for _, k := range ks {
			if err := add(p.fault, k); err != nil {
				return err
			}
		}
	}

	var mu sync.Mutex
	write := func(r bench.Row) { mu.Lock(); raw.Write(r); mu.Unlock() }
	// login is one authentication through client cl; it reports acceptance.
	login := func(op string, cd cond, cl *ethclient.Client, acct bench.Account, n int, t0 time.Time) bool {
		extra := map[string]any{"condition": cd.src.name(), "fault": cd.src.fault, "param": cd.src.param,
			"trial": n, "account_id": acct.ID}
		row := bench.Row{RunID: cm.runID, Rep: 1, Iter: n, Op: op, Chain: cm.chain, Node: cd.src.name(), Extra: extra}
		if t, err := anvil.Tip(ctx); err == nil {
			extra["tip_real"] = t.Number.Uint64()
		}
		start := time.Now()
		g, err := bench.GenerateCode(ctx, cl, *c, acct.Secret)
		extra["gen_ms"] = bench.Since(start)
		if err != nil {
			row.Outcome, row.TS = bench.Fail, time.Now()
			row.Reason, _ = bench.ErrReason(err)
			if strings.Contains(err.Error(), "not found") {
				row.Reason = "block_not_found"
			}
			extra["total_ms"] = bench.Since(t0)
			write(row)
			return false
		}
		extra["tip_client"], extra["height"] = g.TipBlock, g.Height
		v, verr := srv.VerifyAs(ctx, "wbotp", acct.ID, g.Code, "")
		row.Outcome, row.Reason, row.LatencyMs, row.TS = v.Outcome(), v.Reason, v.RoundTripMs, v.Sent
		if verr != nil {
			row.Outcome, row.Reason = bench.Reject, "error"
		}
		extra["tip_server"], extra["offset"] = v.Tip, int64(g.TipBlock)-int64(v.Tip)
		extra["total_ms"] = bench.Since(t0)
		write(row)
		return v.Valid
	}

	type job struct{ ci, n int }
	var jobs []job
	for i := range conds {
		for n := 1; n <= *trials; n++ {
			jobs = append(jobs, job{i, n})
		}
	}
	mrand.Shuffle(len(jobs), func(i, j int) { jobs[i], jobs[j] = jobs[j], jobs[i] })
	logf("%d conditions, %d trials, ~%s", len(conds), len(jobs), (time.Duration(len(jobs)) * *spacing).Round(time.Second))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(cd cond, n int) {
			defer wg.Done()
			acct := bench.NewAccount(cm.master, "r14")
			t0 := time.Now()
			if !login("faulty", cd, cd.cl, acct, n, t0) && ctx.Err() == nil {
				login("switch", cd, conds[0].cl, acct, n, t0)
			}
		}(conds[j.ci], j.n)
		if (i+1)%250 == 0 {
			logf("  %d/%d", i+1, len(jobs))
		}
		if err := sleepCtx(ctx, *spacing); err != nil {
			break
		}
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return raw.Flush()
}

func summarizeR14(dir string) error {
	rs, err := bench.ReadCSV(filepath.Join(dir, "raw.csv"))
	if err != nil {
		return err
	}
	var rep bench.Report
	rep.Header(header(dir, "R14 — Faults of the client's block source", rs, "7", "3",
		"see table: acceptance per source fault, and after one switch to a healthy source"))
	rep.P("The client's own source is faulty; the server and its view are healthy. A failed or rejected login is retried once through a healthy source with the same account. Wilson 95%% intervals.")
	var order []string
	seen := map[string]bool{}
	for _, f := range []string{"healthy", "refused", "503", "hang", "wronghash", "lag", "split", "slow"} {
		ks := map[int]bool{}
		for _, r := range rs {
			if r["fault"] == f {
				ks[r.I("param")] = true
			}
		}
		for _, k := range sortedKeys(ks) {
			for _, r := range rs {
				if r["fault"] == f && r.I("param") == k && !seen[r["condition"]] {
					seen[r["condition"]] = true
					order = append(order, r["condition"])
				}
			}
		}
	}
	t := bench.NewTable("Source", "No code generated", "Accepted [95% CI]", "Failures", "Offsets δ", "Generation median (s)", "Accepted after switch", "Time to accept after switch, median (s)")
	for _, cnd := range order {
		g := bench.Filter(rs, func(r bench.Record) bool { return r["condition"] == cnd && r["op"] == "faulty" })
		s := bench.Filter(rs, func(r bench.Record) bool { return r["condition"] == cnd && r["op"] == "switch" })
		nogen := bench.Filter(g, func(r bench.Record) bool { return r["outcome"] == bench.Fail })
		bad := bench.Filter(g, func(r bench.Record) bool { return r["outcome"] != bench.Accept })
		sent := bench.Filter(g, func(r bench.Record) bool { return r["outcome"] != bench.Fail })
		sw, tt := "–", "–"
		if len(s) > 0 {
			sw = bench.Ratio(bench.CountAccept(s), len(s))
			tt = fmt.Sprintf("%.3f", bench.Median(bench.Floats(s, "total_ms"))/1000)
		}
		t.Add(cnd, fmt.Sprint(len(nogen)), bench.Ratio(bench.CountAccept(g), len(g)), countBy(bad, "reason"),
			countBy(sent, "offset"), fmt.Sprintf("%.3f", bench.Median(bench.Floats(g, "gen_ms"))/1000), sw, tt)
	}
	rep.Table(t)
	return rep.WriteFile(filepath.Join(dir, "summary.md"))
}
