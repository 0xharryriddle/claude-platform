package backend

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func newServer(t *testing.T) (*Server, *httptest.Server) {
	s := &Server{Name: "b1"}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, ts
}

func TestStreamFormat(t *testing.T) {
	_, ts := newServer(t)
	resp := post(t, ts.URL, `{"model":"m","max_tokens":3,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.Header.Get("x-backend") != "b1" || !strings.HasPrefix(resp.Header.Get("content-type"), "text/event-stream") {
		t.Fatalf("headers %v", resp.Header)
	}
	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_delta",
		"content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	var got []string
	sc := bufio.NewScanner(resp.Body)
	var event string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var d struct{ Type string }
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &d); err != nil || d.Type != event {
				t.Fatalf("data %q for event %q", line, event)
			}
			got = append(got, event)
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events %v", got)
	}
}

func TestNonStreaming(t *testing.T) {
	_, ts := newServer(t)
	resp := post(t, ts.URL, `{"model":"m","max_tokens":4,"messages":[{"role":"user","content":"hi"}]}`)
	var m struct {
		Type    string
		Content []struct{ Type, Text string }
		Usage   struct {
			OutputTokens int `json:"output_tokens"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	if m.Type != "message" || len(m.Content) != 1 || m.Content[0].Type != "text" || m.Usage.OutputTokens != 4 {
		t.Fatalf("%+v", m)
	}
}

func TestErrorRate(t *testing.T) {
	s, ts := newServer(t)
	s.SetBehaviour(0, 0, 1)
	resp := post(t, ts.URL, `{"max_tokens":1,"messages":[]}`)
	var e struct {
		Type  string
		Error struct{ Type string }
	}
	json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != 500 || e.Type != "error" || e.Error.Type != "api_error" {
		t.Fatalf("status %d body %+v", resp.StatusCode, e)
	}
	s.SetBehaviour(0, 0, 0)
	if resp := post(t, ts.URL, `{"max_tokens":1,"messages":[]}`); resp.StatusCode != 200 {
		t.Fatalf("status %d with error rate 0", resp.StatusCode)
	}
}

func TestAdminChangesBehaviour(t *testing.T) {
	_, ts := newServer(t)
	resp, err := http.Post(ts.URL+"/_admin", "application/json", strings.NewReader(`{"latency_ms":50}`))
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("admin: %v %v", err, resp)
	}
	start := time.Now()
	post(t, ts.URL, `{"max_tokens":1,"messages":[]}`)
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Fatalf("first byte after %v, want >= 50ms", d)
	}
}

func TestServesH2C(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewHTTPServer(&Server{Name: "b1"})
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	c := &http.Client{Transport: &http.Transport{Protocols: &p}}
	resp, err := c.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != 200 {
		t.Fatalf("proto %s status %d", resp.Proto, resp.StatusCode)
	}
}

func TestErrorStatus429(t *testing.T) {
	s, ts := newServer(t)
	s.SetBehaviour(0, 0, 1)
	s.SetErrorStatus(429)
	resp := post(t, ts.URL, `{"max_tokens":1,"messages":[]}`)
	var e struct{ Error struct{ Type string } }
	json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != 429 || resp.Header.Get("retry-after") != "1" || e.Error.Type != "rate_limit_error" {
		t.Fatalf("status %d retry-after %q type %q", resp.StatusCode, resp.Header.Get("retry-after"), e.Error.Type)
	}
}

func TestAdminSetsErrorStatus(t *testing.T) {
	s, ts := newServer(t)
	s.SetBehaviour(0, 0, 1)
	resp, err := http.Post(ts.URL+"/_admin", "application/json", strings.NewReader(`{"error_status":503}`))
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("admin: %v %v", err, resp)
	}
	resp = post(t, ts.URL, `{"max_tokens":1,"messages":[]}`)
	var e struct{ Error struct{ Type string } }
	json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode != 503 || e.Error.Type != "api_error" || resp.Header.Get("retry-after") != "" {
		t.Fatalf("status %d type %q", resp.StatusCode, e.Error.Type)
	}
}
