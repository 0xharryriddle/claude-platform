package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"platform/agents/shared/session"
)

type stubResolver map[string][]netip.Addr

func (s stubResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := s[host]; ok {
		return a, nil
	}
	return nil, errors.New("no such host")
}

func addrs(ss ...string) []netip.Addr {
	var out []netip.Addr
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func TestRejectsPrivateAndSpecialAddresses(t *testing.T) {
	g := Guard{Resolver: stubResolver{"rebind.example": addrs("93.184.216.34", "10.0.0.5")}}
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "172.16.5.4", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "::1", "fd00::1", "fe80::1", "::ffff:10.0.0.1", "0.0.0.0", "224.0.0.1", "rebind.example"} {
		if _, err := g.Resolve(context.Background(), host); err == nil {
			t.Errorf("%s allowed", host)
		} else {
			var refused *errRefused
			if !errors.As(err, &refused) || refused.decision != "denied_ssrf" || refused.status != 403 {
				t.Errorf("%s: %v, want denied_ssrf 403", host, err)
			}
		}
	}
}

func TestAllowsPublicAddress(t *testing.T) {
	g := Guard{Resolver: stubResolver{"api.example.com": addrs("93.184.216.34")}}
	got, err := g.Resolve(context.Background(), "api.example.com")
	if err != nil || got.String() != "93.184.216.34" {
		t.Fatalf("Resolve = %v, %v", got, err)
	}
	if _, err := g.Resolve(context.Background(), "8.8.8.8"); err != nil {
		t.Fatalf("public literal: %v", err)
	}
}

func TestExceptionPrefixAllowed(t *testing.T) {
	g := Guard{Resolver: stubResolver{}, Exceptions: []netip.Prefix{netip.MustParsePrefix("172.30.0.0/16")}}
	if _, err := g.Resolve(context.Background(), "172.30.1.2"); err != nil {
		t.Fatalf("exception refused: %v", err)
	}
	if _, err := g.Resolve(context.Background(), "172.31.1.2"); err == nil {
		t.Fatal("non-exception private address allowed")
	}
}

func TestUnmappedPrivateHostDeniedThroughProxy(t *testing.T) {
	f := newFixture(t, func(c *ProxyConfig) {
		c.Transport = GuardedTransport(Guard{Resolver: stubResolver{"internal.example": addrs("10.1.2.3")}})
	})
	sessions["sess-ssrf"] = struct {
		org string
		cfg session.Config
	}{"acme", session.Config{Allow: []string{"GET internal.example/x", "GET 169.254.169.254/latest"}}}
	for _, u := range []string{"https://internal.example/x", "https://169.254.169.254/latest"} {
		resp, err := f.client(t, "sess-ssrf").Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Fatalf("%s = %d, want 403", u, resp.StatusCode)
		}
	}
	for _, e := range f.audit.all() {
		if e.Decision != "denied_ssrf" {
			t.Fatalf("audit = %+v", e)
		}
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/repos/demo/issues" {
			http.Redirect(w, r, "http://127.0.0.1:1/metadata", http.StatusFound)
		}
	}))
	defer target.Close()
	f := newFixture(t, func(c *ProxyConfig) { c.Upstreams = map[string]string{"fakeapi.local": target.URL} })
	c := f.client(t, "sess-a")
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse } // observe what the proxy relays
	resp, err := c.Post("https://fakeapi.local/repos/demo/issues", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || hits != 1 {
		t.Fatalf("status = %d, upstream hits = %d; want the 302 relayed, not followed", resp.StatusCode, hits)
	}
}
