package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"andy-shi88/botp/internal/bench"
)

// runEnv writes env.md: the environment of a run (to-run.md, "Aturan umum").
// Values the container cannot see (host, docker version, git commit, limits)
// are passed in with -set key=value by the shell scripts.
func runEnv(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("env", flag.ExitOnError)
	out := fs.String("out", "env.md", "output file")
	servers := fs.String("servers", "", "comma-separated auth server base URLs to query /status")
	rpcs := fs.String("rpcs", "", "comma-separated name=url JSON-RPC endpoints to query web3_clientVersion (anvil, helios)")
	var sets multiFlag
	fs.Var(&sets, "set", "extra key=value row (repeatable)")
	_ = fs.Parse(args)

	type kv struct{ k, v string }
	var rows []kv
	add := func(k, v string) { rows = append(rows, kv{k, v}) }

	for _, s := range sets {
		k, v, _ := strings.Cut(s, "=")
		add(k, v)
	}
	add("Go (bench client)", runtime.Version())
	add("Dicatat pada", time.Now().UTC().Format(time.RFC3339))

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, u := range splitList(*servers) {
		st, err := bench.NewServer(u, nil).Status(cctx)
		if err != nil {
			add("Server "+u, "unreachable: "+err.Error())
			continue
		}
		rt, _ := st["runtime"].(map[string]any)
		add("Server "+u+" versi", fmt.Sprint(st["version"]))
		add("Server "+u+" Go", fmt.Sprint(st["go_version"]))
		add("Server "+u+" backend state", fmt.Sprint(st["state_backend"]))
		add("Server "+u+" w", fmt.Sprint(rt["window"]))
		add("Server "+u+" batas usia cache (ms)", fmt.Sprint(rt["max_cache_age_ms"]))
		add("Server "+u+" replay check", fmt.Sprint(rt["replay_check"]))
		add("Server "+u+" poll interval (ms)", fmt.Sprint(st["poll_interval_ms"]))
		add("Server "+u+" refresh attempts", fmt.Sprint(st["refresh_attempts"]))
		add("Server "+u+" RPC", fmt.Sprint(st["rpc_url"]))
	}
	for _, p := range splitList(*rpcs) {
		name, u, ok := strings.Cut(p, "=")
		if !ok {
			name, u = p, p
		}
		add(name+" (web3_clientVersion)", bench.ClientVersion(cctx, u))
	}

	t := bench.NewTable("Field", "Value")
	for _, r := range rows {
		t.Add(r.k, strings.ReplaceAll(r.v, "|", "/"))
	}
	content := "# Lingkungan run\n\n" + t.String()
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	// Several runs may share a directory (e.g. R2 anvil + light node): append.
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, _ := f.Stat(); st.Size() > 0 {
		content = "\n" + strings.Replace(content, "# Lingkungan run", "## Lingkungan run (tambahan)", 1)
	}
	_, err = f.WriteString(content)
	return err
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(s string) error { *m = append(*m, s); return nil }

// runSample streams docker stats for the named containers into cpu.csv until
// interrupted. Run it in the background around an experiment.
func runSample(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sample", flag.ExitOnError)
	out := fs.String("out", "cpu.csv", "output CSV")
	containers := fs.String("containers", "", "comma-separated container names")
	socket := fs.String("socket", "/var/run/docker.sock", "docker socket")
	_ = fs.Parse(args)

	names := splitList(*containers)
	if len(names) == 0 {
		return fmt.Errorf("-containers is required")
	}
	w, err := bench.OpenCSV(*out, []string{"ts", "container", "cpu_pct", "mem_mb"})
	if err != nil {
		return err
	}
	defer w.Close()

	d := bench.NewDocker(*socket)
	ch := make(chan bench.Sample, 64)
	for _, n := range names {
		go d.StreamStats(ctx, n, ch)
	}
	logf("sampling %s -> %s", strings.Join(names, ","), *out)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case s := <-ch:
			_ = w.WriteMap(map[string]any{"ts": s.TS, "container": s.Container, "cpu_pct": s.CPUPct, "mem_mb": s.MemMB})
		case <-tick.C:
			_ = w.Flush()
		case <-ctx.Done():
			return nil
		}
	}
}

// runGenCert writes a self-signed certificate for the server's TLS mode (R8).
func runGenCert(args []string) error {
	fs := flag.NewFlagSet("gencert", flag.ExitOnError)
	dir := fs.String("dir", ".", "output directory for cert.pem and key.pem")
	hosts := fs.String("hosts", "localhost,wbotp-server,127.0.0.1", "comma-separated SANs")
	_ = fs.Parse(args)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "wbotp-testbed"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     splitList(*hosts),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*dir, "cert.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(*dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o644)
}

// runHealth is the container healthcheck: GET /status over http, then https.
func runHealth(ctx context.Context, args []string) error {
	addr := "127.0.0.1:8080"
	if len(args) > 0 {
		addr = args[0]
	}
	cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var last error
	for _, scheme := range []string{"http://", "https://"} {
		if _, err := bench.NewServer(scheme+addr, bench.NewHTTPClient(2*time.Second, 1)).Status(cctx); err == nil {
			return nil
		} else {
			last = err
		}
	}
	return last
}

// writeJSONFile is used for small side files (e.g. config snapshots).
func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// countBy counts records by the value of col, sorted by count desc.
func countBy(rs []bench.Record, col string) string {
	m := map[string]int{}
	for _, r := range rs {
		k := r[col]
		if k == "" {
			k = "(kosong)"
		}
		m[k]++
	}
	type kc struct {
		k string
		c int
	}
	var l []kc
	for k, c := range m {
		l = append(l, kc{k, c})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].c > l[j].c || (l[i].c == l[j].c && l[i].k < l[j].k) })
	var parts []string
	for _, x := range l {
		parts = append(parts, fmt.Sprintf("%s: %d", x.k, x.c))
	}
	if len(parts) == 0 {
		return "–"
	}
	return strings.Join(parts, ", ")
}

func bigU(v uint64) *big.Int { return new(big.Int).SetUint64(v) }
