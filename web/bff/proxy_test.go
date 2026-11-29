package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

var testUI = fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>ui</title>")}}

// setup starts upstream h and returns a BFF test server with one target "t" (key "secret").
func setup(t *testing.T, h http.HandlerFunc) (*httptest.Server, *httptest.Server) {
	t.Helper()
	up := httptest.NewServer(h)
	t.Cleanup(up.Close)
	ts, err := parseConfig([]byte(`{"targets": [{"name": "t", "url": "`+up.URL+`", "key_env": "K", "models": ["m"]}]}`),
		env(map[string]string{"K": "secret"}))
	if err != nil {
		t.Fatal(err)
	}
	bff := httptest.NewServer(newHandler(ts, testUI))
	t.Cleanup(bff.Close)
	return up, bff
}

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestTargetsHideURLAndKey(t *testing.T) {
	up, bff := setup(t, func(w http.ResponseWriter, r *http.Request) {})
	resp, err := http.Get(bff.URL + "/api/targets")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := strings.TrimSpace(string(b)); got != `[{"name":"t","models":["m"]}]` {
		t.Fatalf("body = %s", got)
	}
	if strings.Contains(string(b), up.URL) || strings.Contains(string(b), "secret") {
		t.Fatal("targets leak URL or key")
	}
}

func TestProxyAddsKeyAndIDs(t *testing.T) {
	seen := make(chan http.Header, 1)
	_, bff := setup(t, func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(404)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	})
	resp := post(t, bff.URL+"/api/messages?target=t", `{"model":"m"}`)
	body, _ := io.ReadAll(resp.Body)
	h := <-seen
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if h.Get("x-api-key") != "secret" || h.Get("anthropic-version") != "2023-06-01" {
		t.Fatalf("upstream headers %v", h)
	}
	if !regexp.MustCompile(`^req_[0-9a-f]{24}$`).MatchString(h.Get("request-id")) {
		t.Fatalf("request-id %q", h.Get("request-id"))
	}
	if !regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`).MatchString(h.Get("traceparent")) {
		t.Fatalf("traceparent %q", h.Get("traceparent"))
	}
	if resp.Header.Get("request-id") != h.Get("request-id") {
		t.Fatalf("response request-id %q, sent %q", resp.Header.Get("request-id"), h.Get("request-id"))
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			if strings.Contains(v, "secret") {
				t.Fatalf("header %s leaks the key", k)
			}
		}
	}
	if strings.Contains(string(body), "secret") {
		t.Fatal("body leaks the key")
	}
}

func TestProxyCopiesHeaders(t *testing.T) {
	_, bff := setup(t, func(w http.ResponseWriter, r *http.Request) {
		for k, v := range map[string]string{"x-l7": "l7-a1", "x-backend": "backend-2", "retry-after": "3",
			"request-id": "req_upstream", "x-other": "no", "content-type": "application/json"} {
			w.Header().Set(k, v)
		}
		w.WriteHeader(429)
		io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	})
	resp := post(t, bff.URL+"/api/messages?target=t", `{}`)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 429 || string(body) != `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}` {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	want := map[string]string{"x-l7": "l7-a1", "x-backend": "backend-2", "retry-after": "3",
		"request-id": "req_upstream", "content-type": "application/json", "x-other": ""}
	for k, v := range want {
		if got := resp.Header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func TestProxyStreamsBeforeUpstreamEnds(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	_, bff := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	got := make(chan string, 1)
	go func() {
		resp, err := http.Post(bff.URL+"/api/messages?target=t", "application/json", strings.NewReader(`{}`))
		if err != nil {
			got <- err.Error()
			return
		}
		defer resp.Body.Close()
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		got <- line
	}()
	select {
	case line := <-got:
		if line != "event: message_start\n" {
			t.Fatalf("first line %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first event not flushed before the upstream finished")
	}
}

func TestClientCancelCancelsUpstream(t *testing.T) {
	cancelled := make(chan struct{})
	_, bff := setup(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "event: ping\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(cancelled)
	})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", bff.URL+"/api/messages?target=t", strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bufio.NewReader(resp.Body).ReadByte()
	cancel()
	resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request not cancelled")
	}
}

func TestProxyErrors(t *testing.T) {
	up, bff := setup(t, func(w http.ResponseWriter, r *http.Request) {})
	huge := `{"x":"` + strings.Repeat("a", 1<<20) + `"}`
	cases := []struct {
		name, path, body string
		status           int
		errType, prefix  string
	}{
		{"no target", "/api/messages", `{}`, 400, "invalid_request_error", ""},
		{"unknown target", "/api/messages?target=zzz", `{}`, 400, "invalid_request_error", ""},
		{"too large", "/api/messages?target=t", huge, 413, "invalid_request_error", ""},
		{"not json", "/api/messages?target=t", `{`, 400, "invalid_request_error", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { checkError(t, post(t, bff.URL+c.path, c.body), c.status, c.errType, c.prefix) })
	}
	t.Run("upstream down", func(t *testing.T) {
		up.Close()
		checkError(t, post(t, bff.URL+"/api/messages?target=t", `{}`), 502, "api_error", "upstream: ")
	})
}

func checkError(t *testing.T, resp *http.Response, status int, errType, prefix string) {
	t.Helper()
	var e struct {
		Type  string `json:"type"`
		Error struct{ Type, Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("body is not the error envelope: %v", err)
	}
	if resp.StatusCode != status || e.Type != "error" || e.Error.Type != errType || !strings.HasPrefix(e.Error.Message, prefix) {
		t.Fatalf("status %d, envelope %+v", resp.StatusCode, e)
	}
}

func TestSPAFallback(t *testing.T) {
	_, bff := setup(t, func(w http.ResponseWriter, r *http.Request) {})
	resp, err := http.Get(bff.URL + "/chat/abc")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "<title>ui</title>") {
		t.Fatalf("status %d body %s", resp.StatusCode, b)
	}
	empty := httptest.NewServer(newHandler(nil, fstest.MapFS{}))
	defer empty.Close()
	resp, err = http.Get(empty.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("no UI: status %d, want 503", resp.StatusCode)
	}
}

func TestProxyEchoesTraceparent(t *testing.T) {
	seen := make(chan string, 1)
	_, bff := setup(t, func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("traceparent")
		w.Header().Set("traceparent", "00-upstream-should-not-win")
	})
	resp := post(t, bff.URL+"/api/messages?target=t", `{}`)
	if sent := <-seen; resp.Header.Get("traceparent") != sent {
		t.Fatalf("response traceparent %q, sent %q", resp.Header.Get("traceparent"), sent)
	}
}
