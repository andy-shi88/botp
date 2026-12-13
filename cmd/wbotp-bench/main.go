// wbotp-bench runs the R1–R9 experiments from to-run.md and writes their
// results in the agreed layout:
//
//	results/R{n}/raw.csv      per-iteration rows (common columns + extras)
//	results/R{n}/summary.md   tables in the to-run.md format
//	results/R{n}/*.csv|*.svg  experiment-specific files
//
// Every experiment is two steps, so a summary can be rebuilt from the raw data:
//
//	wbotp-bench r1 -dir /results/R1 -run-id R1-... [flags]
//	wbotp-bench summarize r1 -dir /results/R1
//
// Utilities: env (writes env.md), sample (docker CPU/memory sampler),
// gencert (self-signed TLS cert for R8).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"andy-shi88/botp/internal/bench"
)

type experiment struct {
	run       func(ctx context.Context, args []string) error
	summarize func(dir string) error
	about     string
}

var experiments = map[string]experiment{
	"r1":  {runR1, summarizeR1, "replay and atomicity (anvil)"},
	"r2":  {runR2, summarizeR2, "verify paths, cache refresh, CPU, Helios traffic"},
	"r3":  {runR3, summarizeR3, "block-offset tolerance sweep (anvil)"},
	"r4":  {runR4, summarizeR4, "end-to-end WB-OTP vs bOTP on a real chain"},
	"r5":  {runR5, summarizeR5, "availability with a dependency down"},
	"r6":  {runR6, summarizeR6, "code lifetime on a real chain"},
	"r7":  {runR7, summarizeR7, "reorg handling (anvil)"},
	"r8":  {runR8, summarizeR8, "open-loop load test"},
	"r9":  {runR9, summarizeR9, "OTP generation per client node"},
	"r10": {runR10, summarizeR10, "freshness with a stalled but responsive chain view; server clock shifts"},
	"r11": {runR11, summarizeR11, "consumed-state lifecycle: restart, store loss, rollback, replicas"},
	"r12": {runR12, summarizeR12, "online guessing and the attempt limit; lockout denial of service (anvil)"},
	"r13": {runR13, summarizeR13, "testbed baseline: TOTP and HOTP under clock skew and desync (anvil)"},
	"r14": {runR14, summarizeR14, "faults of the client's block source: unavailable, lagging, slow, inconsistent (anvil)"},
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: wbotp-bench <r1..r14|summarize rN|env|sample|gencert> [flags]")
	var names []string
	for k := range experiments {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		fmt.Fprintf(os.Stderr, "  %-4s %s\n", k, experiments[k].about)
	}
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "summarize":
		if len(args) < 1 {
			usage()
		}
		e, ok := experiments[strings.ToLower(args[0])]
		if !ok {
			usage()
		}
		fs := flag.NewFlagSet("summarize", flag.ExitOnError)
		dir := fs.String("dir", ".", "results directory of the experiment")
		_ = fs.Parse(args[1:])
		err = e.summarize(*dir)
		if err == nil {
			fmt.Printf("wrote %s\n", filepath.Join(*dir, "summary.md"))
		}
	case "env":
		err = runEnv(ctx, args)
	case "sample":
		err = runSample(ctx, args)
	case "gencert":
		err = runGenCert(args)
	case "health":
		err = runHealth(ctx, args)
	default:
		e, ok := experiments[strings.ToLower(cmd)]
		if !ok {
			usage()
		}
		err = e.run(ctx, args)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// common holds the flags every experiment takes.
type common struct {
	dir    string
	runID  string
	chain  string
	master string
}

func (c *common) register(fs *flag.FlagSet, defChain string) {
	fs.StringVar(&c.dir, "dir", ".", "results directory (results/R{n})")
	fs.StringVar(&c.runID, "run-id", "", "run id (default: generated)")
	fs.StringVar(&c.chain, "chain", defChain, "chain label written to raw.csv")
	fs.StringVar(&c.master, "master-secret", "supersecret", "server MASTER_SECRET (per-account secrets are derived from it)")
}

func (c *common) finish(prefix string) error {
	if c.runID == "" {
		c.runID = prefix + "-" + time.Now().UTC().Format("20060102T150405Z")
	}
	return os.MkdirAll(c.dir, 0o755)
}

func (c *common) path(name string) string { return filepath.Join(c.dir, name) }

func parseInts(s string) ([]int, error) {
	var out []int
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(p, "..") {
			ab := strings.SplitN(p, "..", 2)
			a, err1 := strconv.Atoi(ab[0])
			b, err2 := strconv.Atoi(ab[1])
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("bad range %q", p)
			}
			for i := a; i <= b; i++ {
				out = append(out, i)
			}
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("bad int %q", p)
		}
		out = append(out, n)
	}
	return out, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func logf(format string, a ...any) {
	fmt.Printf("%s  %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
}

// header builds the summary.md header from raw rows and env.md.
func header(dir, title string, rs []bench.Record, w, c, conclusion string) bench.Header {
	chain := "?"
	if len(rs) > 0 {
		chain = rs[0]["chain"]
	}
	return bench.Header{
		Title:      title,
		RunIDs:     bench.RunIDs(rs),
		Date:       bench.FirstTS(rs),
		Commit:     bench.EnvValue(dir, "Commit testbed"),
		W:          w,
		C:          c,
		Chain:      chain,
		Conclusion: conclusion,
	}
}

func verdict(ok bool, deviation string) string {
	if ok {
		return "sesuai harapan"
	}
	return "menyimpang: " + deviation
}
