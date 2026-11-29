package l7

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/0xharryriddle/claude-platform/edge/backend"
)

// h2cBackend starts the fake backend over h2c and returns it with its URL.
func h2cBackend(t *testing.T, name string, h http.Handler) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := backend.NewHTTPServer(h)
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	u, _ := url.Parse("http://" + ln.Addr().String())
	return u
}

func gateway(t *testing.T, tr *http.Transport, urls ...*url.URL) (*Gateway, *httptest.Server) {
	t.Helper()
	p, _ := NewPolicy("p2c", rnd())
	pool := &Pool{Policy: p}
	for i, u := range urls {
		pool.Backends = append(pool.Backends, &Backend{Name: "b" + string(rune('1'+i)), URL: u})
	}
	if tr == nil {
		tr = NewTransport()
	}
	g := &Gateway{Pool: pool, Transport: tr}
	ts := httptest.NewServer(g)
	t.Cleanup(ts.Close)
	return g, ts
}

const streamBody = `{"model":"m","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hi"}]}`

func TestGatewayProxiesStream(t *testing.T) {
	var seen http.Header
	b := &backend.Server{Name: "b1"}
	u := h2cBackend(t, "b1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		if r.ProtoMajor != 2 {
			t.Errorf("upstream proto %s, want HTTP/2", r.Proto)
		}
		b.ServeHTTP(w, r)
	}))
	_, ts := gateway(t, nil, u)
	req, _ := http.NewRequest("POST", ts.URL+"/v1/messages", strings.NewReader(streamBody))
	req.Header.Set("Connection", "X-Hop")
	req.Header.Set("X-Hop", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	stop := false
	for sc.Scan() {
		stop = stop || sc.Text() == "event: message_stop"
	}
	if !stop || resp.Header.Get("x-backend") != "b1" {
		t.Fatalf("stop=%v x-backend=%q", stop, resp.Header.Get("x-backend"))
	}
	if seen.Get("request-id") == "" || seen.Get("traceparent") == "" {
		t.Errorf("upstream headers lack request-id/traceparent: %v", seen)
	}
	if seen.Get("X-Hop") != "" {
		t.Error("hop-by-hop header forwarded")
	}
}

func errType(t *testing.T, resp *http.Response) string {
	t.Helper()
	var e struct {
		Type  string
		Error struct{ Type string }
	}
	json.NewDecoder(resp.Body).Decode(&e)
	resp.Body.Close()
	if e.Type != "error" {
		t.Errorf("not an error envelope (status %d)", resp.StatusCode)
	}
	return e.Error.Type
}

func TestGatewayRoutes(t *testing.T) {
	u := h2cBackend(t, "b1", &backend.Server{Name: "b1"})
	_, ts := gateway(t, nil, u)
	resp, _ := http.Get(ts.URL + "/nope")
	if resp.StatusCode != 404 || errType(t, resp) != "not_found_error" {
		t.Errorf("unknown route: %d", resp.StatusCode)
	}
	if resp, _ := http.Get(ts.URL + "/v1/models"); resp.StatusCode != 200 {
		t.Errorf("/v1/models: %d", resp.StatusCode)
	}

	_, none := gateway(t, nil)
	resp, _ = http.Post(none.URL+"/v1/messages", "application/json", strings.NewReader(streamBody))
	if resp.StatusCode != 503 || resp.Header.Get("retry-after") != "1" || errType(t, resp) != "overloaded_error" {
		t.Errorf("no backend: %d retry-after %q", resp.StatusCode, resp.Header.Get("retry-after"))
	}

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed, _ := url.Parse("http://" + ln.Addr().String())
	ln.Close()
	_, down := gateway(t, nil, closed)
	resp, _ = http.Post(down.URL+"/v1/messages", "application/json", strings.NewReader(streamBody))
	if resp.StatusCode != 502 || errType(t, resp) != "api_error" {
		t.Errorf("closed backend: %d", resp.StatusCode)
	}

	slow := &backend.Server{Name: "slow"}
	slow.SetBehaviour(500*time.Millisecond, 0, 0)
	tr := NewTransport()
	tr.ResponseHeaderTimeout = 100 * time.Millisecond
	_, timeout := gateway(t, tr, h2cBackend(t, "slow", slow))
	resp, _ = http.Post(timeout.URL+"/v1/messages", "application/json", strings.NewReader(streamBody))
	if resp.StatusCode != 504 || errType(t, resp) != "api_error" {
		t.Errorf("slow backend: %d", resp.StatusCode)
	}
}

func TestClientCancelReleasesInflight(t *testing.T) {
	cancelled := make(chan struct{})
	b := &backend.Server{Name: "b1"}
	b.SetBehaviour(0, 50*time.Millisecond, 0)
	u := h2cBackend(t, "b1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.ServeHTTP(w, r)
		if r.Context().Err() != nil {
			close(cancelled)
		}
	}))
	g, ts := gateway(t, nil, u)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", ts.URL+"/v1/messages",
		strings.NewReader(`{"max_tokens":1000,"stream":true,"messages":[]}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bufio.NewReader(resp.Body).ReadString('\n')
	cancel()
	resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("backend request not cancelled within 1s")
	}
	deadline := time.Now().Add(time.Second)
	for g.Inflight() != 0 || g.Pool.Backends[0].Inflight() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("inflight gateway=%d backend=%d", g.Inflight(), g.Pool.Backends[0].Inflight())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
