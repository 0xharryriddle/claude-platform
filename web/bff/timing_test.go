package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestTimingHeaderFormat(t *testing.T) {
	tm := &timings{dns: 400 * time.Microsecond, connect: 1250 * time.Microsecond,
		tls: 3100 * time.Microsecond, ttfb: 212 * time.Millisecond}
	if got, want := tm.header(), "dns;dur=0.4, connect;dur=1.3, tls;dur=3.1, ttfb;dur=212.0"; got != want {
		t.Fatalf("header %q, want %q", got, want)
	}
}

func TestTimingReusedConnection(t *testing.T) {
	ctx, tm := withTimings(context.Background())
	tr := httptrace.ContextClientTrace(ctx)
	tr.GotConn(httptrace.GotConnInfo{Reused: true})
	tr.WroteRequest(httptrace.WroteRequestInfo{})
	time.Sleep(2 * time.Millisecond)
	tr.GotFirstResponseByte()
	if !regexp.MustCompile(`^ttfb;dur=\d+\.\d$`).MatchString(tm.header()) {
		t.Fatalf("header %q, want only ttfb", tm.header())
	}
}

func TestTimingNewConnection(t *testing.T) {
	ctx, tm := withTimings(context.Background())
	tr := httptrace.ContextClientTrace(ctx)
	tr.DNSStart(httptrace.DNSStartInfo{})
	tr.DNSDone(httptrace.DNSDoneInfo{})
	tr.ConnectStart("tcp", "x")
	tr.ConnectDone("tcp", "x", nil)
	tr.TLSHandshakeStart()
	tr.TLSHandshakeDone(tls.ConnectionState{}, nil)
	tr.GotConn(httptrace.GotConnInfo{})
	tr.WroteRequest(httptrace.WroteRequestInfo{})
	tr.GotFirstResponseByte()
	h := tm.header()
	for _, name := range []string{"dns;", "connect;", "tls;", "ttfb;"} {
		if !strings.Contains(h, name) {
			t.Fatalf("header %q lacks %s", h, name)
		}
	}
}

func TestProxySetsServerTiming(t *testing.T) {
	_, bff := setup(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("{}")) })
	resp := post(t, bff.URL+"/api/messages?target=t", `{}`)
	if h := resp.Header.Get("Server-Timing"); !strings.Contains(h, "connect;dur=") || !strings.Contains(h, "ttfb;dur=") {
		t.Fatalf("Server-Timing %q", h)
	}
}

// Happy eyeballs dials IPv4 and IPv6 in parallel, so connect hooks run on
// several goroutines at once; under -race this must stay clean.
func TestTimingHooksConcurrent(t *testing.T) {
	ctx, tm := withTimings(context.Background())
	tr := httptrace.ContextClientTrace(ctx)
	done := make(chan struct{})
	for range 4 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 200 {
				tr.ConnectStart("tcp", "x")
				tr.ConnectDone("tcp", "x", nil)
			}
		}()
	}
	for range 4 {
		<-done
	}
	_ = tm.header()
}
