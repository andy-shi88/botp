package main

import (
	"encoding/csv"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestProxy(t *testing.T, upstreams ...string) *proxy {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "log.csv"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	p := &proxy{name: "exec", logw: csv.NewWriter(f), logf: f, tryTO: time.Second, cooldown: time.Minute,
		client: &http.Client{}}
	for _, s := range upstreams {
		u, _ := url.Parse(s)
		p.ups = append(p.ups, &upstream{url: u})
	}
	return p
}

func do(t *testing.T, p *proxy, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"method":"eth_blockNumber"}`)))
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func TestFailoverOnBlockedAndBrokenUpstream(t *testing.T) {
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "A") }))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "B") }))
	defer b.Close()
	p := newTestProxy(t, a.URL, b.URL)

	if code, body := do(t, p, "/"); code != 200 || body != "A" {
		t.Fatalf("primary: %d %q", code, body)
	}
	p.ups[0].blocked = "drop"
	if code, body := do(t, p, "/"); code != 200 || body != "B" {
		t.Fatalf("primary blocked: %d %q, want B", code, body)
	}
	// Primary cools down: B is tried first even after unblocking.
	p.ups[0].blocked = ""
	if _, body := do(t, p, "/"); body != "B" {
		t.Fatalf("during cooldown: %q, want B", body)
	}
	p.ups[0].coolTo = time.Time{}
	if _, body := do(t, p, "/"); body != "A" {
		t.Fatalf("after cooldown: %q, want A", body)
	}
	// Both down: the role fails.
	p.ups[0].blocked, p.ups[1].blocked = "503", "drop"
	if code, _ := do(t, p, "/"); code < 500 {
		t.Fatalf("both down: HTTP %d", code)
	}
}

func TestFailoverOn5xx(t *testing.T) {
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusTooManyRequests)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.URL.Path+"?"+r.URL.RawQuery)
	}))
	defer b.Close()
	p := newTestProxy(t, a.URL, b.URL+"/base")
	if code, body := do(t, p, "/eth/v1/x?y=1"); code != 200 || body != "/base/eth/v1/x?y=1" {
		t.Fatalf("got %d %q", code, body)
	}
}
