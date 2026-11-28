package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"platform/agents/shared/session"
	"platform/agents/shared/token"
)

var tokenKey = []byte("egress-test-key-egress-test-key!")

func testCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	cert, _ := x509.ParseCertificate(der)
	return cert, key
}

type memAudit struct {
	mu      sync.Mutex
	entries []AuditEntry
}

func (m *memAudit) Record(_ context.Context, e AuditEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, e)
}

func (m *memAudit) all() []AuditEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]AuditEntry(nil), m.entries...)
}

type fixture struct {
	proxy    *httptest.Server
	upstream *httptest.Server
	audit    *memAudit
	ca       *x509.Certificate
	spans    *tracetest.SpanRecorder
	hits     []string
	mu       sync.Mutex
}

var sessions = map[string]struct {
	org string
	cfg session.Config
}{
	"sess-a": {"acme", session.Config{Allow: []string{"POST fakeapi.local/repos/*/issues"}}},
	"sess-b": {"acme", session.Config{Allow: []string{"GET fakeapi.local/admin"}}},
}

func lookup(_ context.Context, id string) (string, session.Config, error) {
	s, ok := sessions[id]
	if !ok {
		return "", session.Config{}, errors.New("unknown session")
	}
	return s.org, s.cfg, nil
}

func newFixture(t *testing.T, mutate func(*ProxyConfig)) *fixture {
	t.Helper()
	f := &fixture{audit: &memAudit{}, spans: tracetest.NewSpanRecorder()}
	f.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits = append(f.hits, r.Method+" "+r.URL.Path+" auth="+r.Header.Get("Authorization"))
		f.mu.Unlock()
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"number":1}`)
	}))
	t.Cleanup(f.upstream.Close)
	caCert, caKey := testCA(t)
	f.ca = caCert
	cfg := ProxyConfig{
		TokenKey:  tokenKey,
		Sessions:  lookup,
		Certs:     NewCertCache(caCert, caKey),
		Upstreams: map[string]string{"fakeapi.local": f.upstream.URL},
		Audit:     f.audit,
		Tracer:    sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(f.spans)).Tracer("egress"),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	f.proxy = httptest.NewServer(NewProxy(cfg))
	t.Cleanup(f.proxy.Close)
	return f
}

// client goes through the proxy like the sandbox does: token in the proxy URL.
func (f *fixture) client(t *testing.T, sessionID string) *http.Client {
	t.Helper()
	pu, _ := url.Parse(f.proxy.URL)
	if sessionID != "" {
		pu.User = url.UserPassword("sbx", token.Sign(tokenKey, sessionID, time.Now().Add(time.Minute)))
	}
	pool := x509.NewCertPool()
	pool.AddCert(f.ca)
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: pool}}}
}

func TestAllowedPatterns(t *testing.T) {
	p := []string{"POST fakeapi.local/repos/*/issues", "GET api.example.com/v1/items"}
	cases := []struct {
		method, host, path string
		want               bool
	}{
		{"POST", "fakeapi.local", "/repos/demo/issues", true},
		{"post", "FAKEAPI.local", "/repos/demo/issues", true},
		{"POST", "fakeapi.local:443", "/repos/demo/issues", true},
		{"GET", "fakeapi.local", "/repos/demo/issues", false},
		{"POST", "fakeapi.local", "/repos/a/b/issues", false},
		{"POST", "fakeapi.local", "/repos/demo/issues/1", false},
		{"POST", "evil.local", "/repos/demo/issues", false},
		{"GET", "api.example.com", "/v1/items", true},
		{"GET", "api.example.com", "/v1/items/", false},
	}
	for _, c := range cases {
		if got := Allowed(p, c.method, c.host, c.path); got != c.want {
			t.Errorf("%s %s%s = %v, want %v", c.method, c.host, c.path, got, c.want)
		}
	}
}

func FuzzAllowed(f *testing.F) {
	f.Add("POST", "fakeapi.local", "/repos/x/issues")
	f.Add("GET", "", "//")
	f.Fuzz(func(t *testing.T, method, host, path string) {
		got := Allowed([]string{"POST fakeapi.local/repos/*/issues"}, method, host, path)
		if got && (strings.Count(strings.Trim(path, "/"), "/") != 2 || !strings.EqualFold(method, "POST")) {
			t.Fatalf("allowed %s %s %s", method, host, path)
		}
	})
}

func TestCertForHostIsSignedByCA(t *testing.T) {
	caCert, caKey := testCA(t)
	c := NewCertCache(caCert, caKey)
	cert, err := c.For("fakeapi.local")
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "fakeapi.local", Roots: pool}); err != nil {
		t.Fatal(err)
	}
	if again, _ := c.For("fakeapi.local"); again != cert {
		t.Fatal("certificate not cached")
	}
	if leaf.NotAfter.Sub(leaf.NotBefore) > 25*time.Hour {
		t.Fatalf("leaf lives %v, want about 24h", leaf.NotAfter.Sub(leaf.NotBefore))
	}
}

func TestConnectWithoutTokenIs407(t *testing.T) {
	f := newFixture(t, nil)
	_, err := f.client(t, "").Post("https://fakeapi.local/repos/demo/issues", "application/json", nil)
	if err == nil || !strings.Contains(err.Error(), "Proxy Authentication Required") {
		t.Fatalf("err = %v, want 407", err)
	}
	if e := f.audit.all(); len(e) != 1 || e[0].Decision != "denied_token" {
		t.Fatalf("audit = %+v", e)
	}
}

func TestAllowedRequestForwarded(t *testing.T) {
	f := newFixture(t, nil)
	resp, err := f.client(t, "sess-a").Post("https://fakeapi.local/repos/demo/issues", "application/json", strings.NewReader(`{"title":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 201 || string(body) != `{"number":1}` {
		t.Fatalf("response = %d %s", resp.StatusCode, body)
	}
	if len(f.hits) != 1 || !strings.HasPrefix(f.hits[0], "POST /repos/demo/issues") {
		t.Fatalf("upstream hits = %v", f.hits)
	}
}

func TestPathOutsideAllowlistIs403(t *testing.T) {
	f := newFixture(t, nil)
	resp, err := f.client(t, "sess-a").Get("https://fakeapi.local/repos/demo/issues")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || len(f.hits) != 0 {
		t.Fatalf("status = %d, upstream hits = %v", resp.StatusCode, f.hits)
	}
}

// Review focus 1: a token only unlocks its own session's allowlist.
func TestTokenScopesAllowlistToItsSession(t *testing.T) {
	f := newFixture(t, nil)
	resp, err := f.client(t, "sess-a").Get("https://fakeapi.local/admin") // only sess-b allows this
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	e := f.audit.all()
	if len(e) != 1 || e[0].SessionID != "sess-a" || e[0].Decision != "denied_allowlist" {
		t.Fatalf("audit = %+v", e)
	}
}

func TestAuditRecordedWithoutBody(t *testing.T) {
	f := newFixture(t, nil)
	resp, err := f.client(t, "sess-a").Post("https://fakeapi.local/repos/demo/issues", "application/json", strings.NewReader(`{"title":"secret body"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	time.Sleep(50 * time.Millisecond)
	e := f.audit.all()
	if len(e) != 1 {
		t.Fatalf("audit = %+v", e)
	}
	got := e[0]
	if got.Method != "POST" || got.Host != "fakeapi.local" || got.Path != "/repos/demo/issues" ||
		got.Status != 201 || got.Decision != "allowed" || got.Bytes != int64(len(`{"number":1}`)) {
		t.Fatalf("entry = %+v", got)
	}
}

func TestHTTPSpanParentedByTraceparent(t *testing.T) {
	f := newFixture(t, nil)
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	req, _ := http.NewRequest("POST", "https://fakeapi.local/repos/demo/issues", strings.NewReader("{}"))
	req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	resp, err := f.client(t, "sess-a").Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	time.Sleep(50 * time.Millisecond)
	spans := f.spans.Ended()
	if len(spans) != 1 || spans[0].SpanContext().TraceID().String() != traceID {
		t.Fatalf("spans = %d, trace = %v", len(spans), spans)
	}
	var typ string
	for _, a := range spans[0].Attributes() {
		if a.Key == "span.type" {
			typ = a.Value.AsString()
		}
	}
	if typ != "HTTP" {
		t.Fatalf("span.type = %q", typ)
	}
	_ = propagation.TraceContext{}
}
