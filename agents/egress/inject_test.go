package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type staticSecrets struct {
	tok string
	err error
}

func (s staticSecrets) Token(context.Context, string, string) (string, error) { return s.tok, s.err }

func TestTokenInjectedAndSandboxHeaderReplaced(t *testing.T) {
	f := newFixture(t, func(c *ProxyConfig) {
		c.Inject = InjectFrom(staticSecrets{tok: "vault-token"}, map[string]string{"fakeapi.local": "fakeapi"})
	})
	req, _ := http.NewRequest("POST", "https://fakeapi.local/repos/demo/issues", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer sandbox-made-this-up")
	resp, err := f.client(t, "sess-a").Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(f.hits) != 1 || !strings.HasSuffix(f.hits[0], "auth=Bearer vault-token") {
		t.Fatalf("upstream saw %v", f.hits)
	}
}

func TestVaultDownFailsClosed(t *testing.T) {
	f := newFixture(t, func(c *ProxyConfig) {
		c.Inject = InjectFrom(staticSecrets{err: errors.New("vault unreachable")}, map[string]string{"fakeapi.local": "fakeapi"})
	})
	resp, err := f.client(t, "sess-a").Post("https://fakeapi.local/repos/demo/issues", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 503 || len(f.hits) != 0 {
		t.Fatalf("status = %d, upstream hits = %v; want 503 and nothing forwarded", resp.StatusCode, f.hits)
	}
	if e := f.audit.all(); len(e) != 1 || e[0].Decision != "vault_unavailable" {
		t.Fatalf("audit = %+v", e)
	}
}

func TestMissingCredentialRefused(t *testing.T) {
	f := newFixture(t, func(c *ProxyConfig) {
		c.Inject = InjectFrom(staticSecrets{err: ErrNoSecret}, map[string]string{"fakeapi.local": "fakeapi"})
	})
	resp, err := f.client(t, "sess-a").Post("https://fakeapi.local/repos/demo/issues", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || len(f.hits) != 0 {
		t.Fatalf("status = %d, hits = %v", resp.StatusCode, f.hits)
	}
}

func TestVaultClientCachesAndExpires(t *testing.T) {
	var calls atomic.Int32
	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer egress-tok" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/secrets/acme/missing" {
			w.WriteHeader(404)
			return
		}
		_, _ = io.WriteString(w, `{"token":"t1"}`)
	}))
	defer vault.Close()
	c := NewVaultClient(vault.URL, "egress-tok", 50*time.Millisecond)
	for range 3 {
		if tok, err := c.Token(context.Background(), "acme", "fakeapi"); err != nil || tok != "t1" {
			t.Fatalf("Token = %q, %v", tok, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("vault called %d times, want 1 (cached)", calls.Load())
	}
	time.Sleep(80 * time.Millisecond)
	_, _ = c.Token(context.Background(), "acme", "fakeapi")
	if calls.Load() != 2 {
		t.Fatalf("vault called %d times after expiry, want 2", calls.Load())
	}
	if _, err := c.Token(context.Background(), "acme", "missing"); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("missing secret: %v", err)
	}
}
