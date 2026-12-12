// rpcproxy sits between the Helios light node and its upstream for one role
// (the execution RPC or the consensus/beacon RPC). It logs every request so R2
// can tell which upstream calls a cache refresh triggers, and it can be told
// to drop traffic so R5 can cut one dependency at a time.
//
//	UPSTREAM=https://mainnet.gateway.tenderly.co NAME=exec LOG=/logs/exec.csv rpcproxy
//
// UPSTREAM may list several upstreams, comma-separated, for the
// redundant-provider runs (R4/R5 with two providers per role). Helios 0.12
// takes one URL per role, so the failover happens here: each request goes to
// the first upstream in the list that is not cooling down after a failure; on
// a transport error, a per-try timeout, HTTP 429 or 5xx, the next one is
// tried. With a single upstream the proxy streams as before.
//
// Admin (same port, never forwarded):
//
//	POST /_proxy/block?mode=drop|hang|503              fail every request (whole role down)
//	POST /_proxy/block?mode=drop|hang|503&upstream=N   fail only upstream N (0-based)
//	POST /_proxy/unblock[?upstream=N]                  forward again
//	GET  /_proxy/status
//
// Env: UPSTREAM_TIMEOUT (per try, default 5s), FAILOVER_COOLDOWN (default 30s).
package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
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

type upstream struct {
	url     *url.URL
	rp      *httputil.ReverseProxy
	blocked string    // "" = forwarding (per-upstream fault injection)
	coolTo  time.Time // skipped until then after a failure
	ok      int64
	failed  int64
}

type proxy struct {
	name     string
	ups      []*upstream
	client   *http.Client
	tryTO    time.Duration
	cooldown time.Duration

	mu      sync.Mutex
	blocked string // "" = forwarding (whole role)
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

// label is the "upstream" column of the log: the role name, plus "#i" when the
// role has several upstreams (R2 reads the single-upstream form).
func (p *proxy) label(i int) string {
	if len(p.ups) == 1 || i < 0 {
		return p.name
	}
	return p.name + "#" + strconv.Itoa(i)
}

func (p *proxy) record(start time.Time, label, method, path string, status int, reqBytes, respBytes int64, blocked string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total++
	_ = p.logw.Write([]string{
		start.UTC().Format("2006-01-02T15:04:05.000Z"),
		label, method, path, strconv.Itoa(status),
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
		p.record(start, p.name, method, r.URL.Path, 0, int64(len(body)), 0, blocked)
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
		p.record(start, p.name, method, r.URL.Path, 0, int64(len(body)), 0, blocked)
		return
	case "503":
		http.Error(w, "blocked by rpcproxy", http.StatusServiceUnavailable)
		p.record(start, p.name, method, r.URL.Path, http.StatusServiceUnavailable, int64(len(body)), 0, blocked)
		return
	}

	if len(p.ups) == 1 || strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		// Streaming path: one upstream, or an event stream that cannot be
		// buffered for failover (sent to the first healthy upstream).
		i := p.pick()
		cw := &countingWriter{ResponseWriter: w}
		p.ups[i].rp.ServeHTTP(cw, r)
		p.record(start, p.label(i), method, r.URL.Path, cw.status, int64(len(body)), cw.n, "")
		return
	}
	p.failover(w, r, body, method, start)
}

// pick returns the first upstream that is neither blocked nor cooling down,
// or 0 if there is none.
func (p *proxy) pick() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for i, u := range p.ups {
		if u.blocked == "" && now.After(u.coolTo) {
			return i
		}
	}
	return 0
}

// order is the try order: upstreams not cooling down first, in list order,
// then the cooling ones, so a request is never refused while any upstream
// might answer.
func (p *proxy) order() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var hot, cold []int
	for i, u := range p.ups {
		if now.After(u.coolTo) {
			hot = append(hot, i)
		} else {
			cold = append(cold, i)
		}
	}
	return append(hot, cold...)
}

var errInjected = errors.New("blocked by rpcproxy (per-upstream fault)")

// try sends the request to upstream i and returns the buffered response.
func (p *proxy) try(ctx context.Context, i int, r *http.Request, body []byte) (*http.Response, []byte, error) {
	p.mu.Lock()
	u := p.ups[i]
	blocked := u.blocked
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, p.tryTO)
	defer cancel()
	switch blocked {
	case "drop":
		return nil, nil, errInjected
	case "hang":
		<-ctx.Done()
		return nil, nil, fmt.Errorf("upstream %d: %w", i, ctx.Err())
	case "503":
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}}, []byte("blocked by rpcproxy\n"), nil
	}
	target := *u.url
	target.Path = joinPath(u.url.Path, r.URL.Path)
	target.RawQuery = r.URL.RawQuery
	out, err := http.NewRequestWithContext(ctx, r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for k, vs := range r.Header {
		if hopByHop(k) {
			continue
		}
		for _, v := range vs {
			out.Header.Add(k, v)
		}
	}
	resp, err := p.client.Do(out)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	return resp, data, nil
}

func (p *proxy) failover(w http.ResponseWriter, r *http.Request, body []byte, method string, start time.Time) {
	var lastStatus int
	var lastErr error
	for _, i := range p.order() {
		t0 := time.Now()
		resp, data, err := p.try(r.Context(), i, r, body)
		bad := err != nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		p.mu.Lock()
		blockedMark := p.ups[i].blocked
		if bad {
			p.ups[i].failed++
			p.ups[i].coolTo = time.Now().Add(p.cooldown)
		} else {
			p.ups[i].ok++
			p.ups[i].coolTo = time.Time{}
		}
		p.mu.Unlock()
		if bad {
			status := 0
			if resp != nil {
				status = resp.StatusCode
				lastStatus = status
			}
			lastErr = err
			// One log row per failed try, so the runs show every failover.
			p.record(t0, p.label(i), method, r.URL.Path, status, int64(len(body)), 0, "failover"+suffix(blockedMark))
			if r.Context().Err() != nil {
				return
			}
			continue
		}
		for k, vs := range resp.Header {
			if hopByHop(k) || strings.EqualFold(k, "Content-Length") {
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		n, _ := w.Write(data)
		p.record(start, p.label(i), method, r.URL.Path, resp.StatusCode, int64(len(body)), int64(n), "")
		return
	}
	// Every upstream failed: answer like the last one did, or as unreachable.
	if lastStatus == 0 {
		lastStatus = http.StatusBadGateway
	}
	msg := "all upstreams failed"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	http.Error(w, msg, lastStatus)
}

func suffix(blocked string) string {
	if blocked == "" {
		return ""
	}
	return ":" + blocked
}

func hopByHop(k string) bool {
	switch http.CanonicalHeaderKey(k) {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer",
		"Transfer-Encoding", "Upgrade", "Host":
		return true
	}
	return false
}

func joinPath(a, b string) string {
	switch {
	case a == "" || a == "/":
		return b
	case b == "" || b == "/":
		return a
	}
	return strings.TrimRight(a, "/") + "/" + strings.TrimLeft(b, "/")
}

func (p *proxy) admin(w http.ResponseWriter, r *http.Request) {
	idx := -1
	if s := r.URL.Query().Get("upstream"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 || n >= len(p.ups) {
			http.Error(w, fmt.Sprintf("upstream must be 0..%d", len(p.ups)-1), http.StatusBadRequest)
			return
		}
		idx = n
		if len(p.ups) == 1 {
			idx = -1 // the only upstream: same as blocking the whole role
		}
	}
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
		if idx >= 0 {
			p.ups[idx].blocked = mode
		} else {
			p.blocked = mode
		}
		p.mu.Unlock()
		log.Printf("%s: blocked (%s)", p.label(idx), mode)
	case "/_proxy/unblock":
		p.mu.Lock()
		if idx >= 0 {
			p.ups[idx].blocked = ""
		} else {
			p.blocked = ""
			for _, u := range p.ups {
				u.blocked = ""
			}
		}
		p.mu.Unlock()
		log.Printf("%s: unblocked", p.label(idx))
	case "/_proxy/status":
	default:
		http.NotFound(w, r)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ups := make([]map[string]any, len(p.ups))
	for i, u := range p.ups {
		ups[i] = map[string]any{"url": u.url.String(), "blocked": u.blocked, "ok": u.ok, "failed": u.failed,
			"cooling": time.Now().Before(u.coolTo)}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"name": p.name, "blocked": p.blocked, "requests": p.total, "upstreams": ups})
}

func envDur(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		log.Printf("invalid %s=%q, using %s", key, v, def)
	}
	return def
}

func main() {
	raw := os.Getenv("UPSTREAM")
	if raw == "" {
		log.Fatal("UPSTREAM is required")
	}
	var ups []*upstream
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		target, err := url.Parse(s)
		if err != nil {
			log.Fatalf("UPSTREAM %q: %v", s, err)
		}
		ups = append(ups, &upstream{url: target})
	}
	if len(ups) == 0 {
		log.Fatal("UPSTREAM lists no upstream")
	}
	name := os.Getenv("NAME")
	if name == "" {
		name = ups[0].url.Hostname()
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

	for _, u := range ups {
		target := u.url
		u.rp = &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.Host = target.Host
			},
			FlushInterval: -1,
			ErrorLog:      log.New(os.Stderr, name+": ", log.LstdFlags),
		}
	}
	p := &proxy{
		name: name, ups: ups, logw: lw, logf: f,
		tryTO:    envDur("UPSTREAM_TIMEOUT", 5*time.Second),
		cooldown: envDur("FAILOVER_COOLDOWN", 30*time.Second),
		client:   &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second}},
	}
	if m := os.Getenv("START_BLOCKED"); m != "" {
		p.blocked = m
	}
	var list []string
	for _, u := range ups {
		list = append(list, u.url.String())
	}
	log.Printf("%s: %s -> %s (log %s, per-try timeout %s, cooldown %s)", name, addr, strings.Join(list, ", "), logPath, p.tryTO, p.cooldown)
	log.Fatal(http.ListenAndServe(addr, p))
}
