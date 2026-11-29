package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"math"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"
)

// timings records the phases of one upstream request. Hooks may run on other
// goroutines (dialing), hence the lock.
type timings struct {
	mu                            sync.Mutex
	dns, connect, tls, ttfb       time.Duration
	dnsAt, connAt, tlsAt, wroteAt time.Time
}

// withTimings returns ctx carrying an httptrace that fills the returned timings.
func withTimings(ctx context.Context) (context.Context, *timings) {
	t := &timings{}
	since := func(start *time.Time, dst *time.Duration) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if !start.IsZero() {
			*dst = time.Since(*start)
		}
	}
	mark := func(dst *time.Time) {
		t.mu.Lock()
		defer t.mu.Unlock()
		*dst = time.Now()
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { mark(&t.dnsAt) },
		DNSDone:           func(httptrace.DNSDoneInfo) { since(&t.dnsAt, &t.dns) },
		ConnectStart:      func(string, string) { mark(&t.connAt) },
		ConnectDone:       func(string, string, error) { since(&t.connAt, &t.connect) },
		TLSHandshakeStart: func() { mark(&t.tlsAt) },
		TLSHandshakeDone:  func(tls.ConnectionState, error) { since(&t.tlsAt, &t.tls) },
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Reused { // a dial raced by this request may have filled them; not this request's cost
				t.mu.Lock()
				t.dns, t.connect, t.tls = 0, 0, 0
				t.mu.Unlock()
			}
		},
		WroteRequest:         func(httptrace.WroteRequestInfo) { mark(&t.wroteAt) },
		GotFirstResponseByte: func() { since(&t.wroteAt, &t.ttfb) },
	}), t
}

// header renders the phases that happened as a Server-Timing value, in ms with
// one decimal; a reused connection has only ttfb.
func (t *timings) header() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var parts []string
	for _, p := range []struct {
		name string
		d    time.Duration
	}{{"dns", t.dns}, {"connect", t.connect}, {"tls", t.tls}, {"ttfb", t.ttfb}} {
		if p.d > 0 || p.name == "ttfb" {
			ms := math.Round(float64(p.d)/float64(time.Millisecond)*10) / 10
			parts = append(parts, fmt.Sprintf("%s;dur=%.1f", p.name, ms))
		}
	}
	return strings.Join(parts, ", ")
}
