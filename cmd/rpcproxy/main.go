// rpcproxy sits between the Helios light node and one upstream (the execution
// RPC or the consensus/beacon RPC). It logs every request so R2 can tell which
// upstream calls a cache refresh triggers, and it can be told to drop traffic
// so R5 can cut one dependency at a time.
//
//	UPSTREAM=https://mainnet.gateway.tenderly.co NAME=exec LOG=/logs/exec.csv rpcproxy
//
// Admin (same port, never forwarded):
//
//	POST /_proxy/block?mode=drop|hang|503   start failing requests
//	POST /_proxy/unblock                    forward again
//	GET  /_proxy/status
package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type proxy struct {
	name string
	rp   *httputil.ReverseProxy

	mu      sync.Mutex
	blocked string // "" = forwarding
	logw    *csv.Writer
	logf    *os.File
	total   int64
}

type countingWriter struct {
	http.ResponseWriter
	status int
	n      int64
}

func (c *countingWriter) WriteHeader(s int) { c.status = s; c.ResponseWriter.WriteHeader(s) }
func (c *countingWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}
func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// rpcMethods extracts JSON-RPC method names (single or batch).
func rpcMethods(body []byte) string {
	var one struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &one) == nil && one.Method != "" {
		return one.Method
	}
	var batch []struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &batch) == nil && len(batch) > 0 {
		names := make([]string, len(batch))
		for i, b := range batch {
			names[i] = b.Method
		}
		return strings.Join(names, "+")
	}
	return ""
}

func (p *proxy) record(start time.Time, method, path string, status int, reqBytes, respBytes int64, blocked string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total++
	_ = p.logw.Write([]string{
		start.UTC().Format("2006-01-02T15:04:05.000Z"),
		p.name, method, path, strconv.Itoa(status),
		strconv.FormatInt(reqBytes, 10), strconv.FormatInt(respBytes, 10),
		strconv.FormatFloat(float64(time.Since(start))/float64(time.Millisecond), 'f', 3, 64),
		blocked,
	})
	p.logw.Flush()
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/_proxy/") {
		p.admin(w, r)
		return
	}
	start := time.Now()
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	method := rpcMethods(body)
	if method == "" {
		method = r.Method + " " + r.URL.Path
	}

	p.mu.Lock()
	blocked := p.blocked
	p.mu.Unlock()
	switch blocked {
	case "drop":
		// Close the connection without a response, like an unreachable host.
		p.record(start, method, r.URL.Path, 0, int64(len(body)), 0, blocked)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	case "hang":
		// Black-hole: never answer; the caller's timeout fires.
		<-r.Context().Done()
		p.record(start, method, r.URL.Path, 0, int64(len(body)), 0, blocked)
		return
	case "503":
		http.Error(w, "blocked by rpcproxy", http.StatusServiceUnavailable)
		p.record(start, method, r.URL.Path, http.StatusServiceUnavailable, int64(len(body)), 0, blocked)
		return
	}

	cw := &countingWriter{ResponseWriter: w}
	p.rp.ServeHTTP(cw, r)
	p.record(start, method, r.URL.Path, cw.status, int64(len(body)), cw.n, "")
}

func (p *proxy) admin(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/_proxy/block":
		mode := r.URL.Query().Get("mode")
		if mode == "" {
			mode = "drop"
		}
		if mode != "drop" && mode != "hang" && mode != "503" {
			http.Error(w, "mode must be drop|hang|503", http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		p.blocked = mode
		p.mu.Unlock()
		log.Printf("%s: blocked (%s)", p.name, mode)
	case "/_proxy/unblock":
		p.mu.Lock()
		p.blocked = ""
		p.mu.Unlock()
		log.Printf("%s: unblocked", p.name)
	case "/_proxy/status":
	default:
		http.NotFound(w, r)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"name": p.name, "blocked": p.blocked, "requests": p.total})
}

func main() {
	upstream := os.Getenv("UPSTREAM")
	if upstream == "" {
		log.Fatal("UPSTREAM is required")
	}
	target, err := url.Parse(upstream)
	if err != nil {
		log.Fatalf("UPSTREAM: %v", err)
	}
	name := os.Getenv("NAME")
	if name == "" {
		name = target.Hostname()
	}
	logPath := os.Getenv("LOG")
	if logPath == "" {
		logPath = "/logs/" + name + ".csv"
	}
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Fatalf("log: %v", err)
	}
	st, _ := f.Stat()
	lw := csv.NewWriter(f)
	if st.Size() == 0 {
		_ = lw.Write([]string{"ts", "upstream", "method", "path", "status", "req_bytes", "resp_bytes", "latency_ms", "blocked"})
		lw.Flush()
	}

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
		},
		FlushInterval: -1,
		ErrorLog:      log.New(os.Stderr, name+": ", log.LstdFlags),
	}
	p := &proxy{name: name, rp: rp, logw: lw, logf: f}
	if m := os.Getenv("START_BLOCKED"); m != "" {
		p.blocked = m
	}
	log.Printf("%s: %s -> %s (log %s)", name, addr, upstream, logPath)
	log.Fatal(http.ListenAndServe(addr, p))
}
