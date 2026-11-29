package load

import (
	"context"
	"time"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0xharryriddle/claude-platform/edge/backend"
)

func run(t *testing.T, url string, stream bool) Result {
	t.Helper()
	return Run(context.Background(), Options{URL: url, Concurrency: 1, Requests: 1, Stream: stream, MaxTokens: 3})
}

func TestLoadCountsBrokenStreams(t *testing.T) {
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		for range 2 {
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n")
		}
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // drop the connection mid-stream
	}))
	defer cut.Close()
	if r := run(t, cut.URL, true); r.Broken != 1 || r.OK != 0 {
		t.Errorf("cut stream: %+v", r)
	}

	full := httptest.NewServer(&backend.Server{Name: "b1"})
	defer full.Close()
	if r := run(t, full.URL, true); r.OK != 1 {
		t.Errorf("full stream: %+v", r)
	}

	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer fail.Close()
	if r := run(t, fail.URL, true); r.HTTPErrors != 1 {
		t.Errorf("500: %+v", r)
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if r := run(t, closed.URL, true); r.ConnErrors != 1 {
		t.Errorf("closed port: %+v", r)
	}
}

func TestLoadRecordsBackends(t *testing.T) {
	b := &backend.Server{Name: "b1"}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-l7", "l7-x")
		b.ServeHTTP(w, r)
	}))
	defer s.Close()
	r := Run(context.Background(), Options{URL: s.URL, Concurrency: 2, Requests: 3, MaxTokens: 2})
	if r.Backends["b1"] != 3 || r.L7s["l7-x"] != 3 || r.OK != 3 {
		t.Fatalf("%+v", r)
	}
	if r.Total.P50 <= 0 || r.TTFB.P99 <= 0 || r.Total.Mean <= 0 {
		t.Fatalf("percentiles not recorded: %+v", r)
	}
}

func TestPercentiles(t *testing.T) {
	p := percentiles([]time.Duration{4, 1, 3, 2})
	if p.P50 != 3 || p.Max != 4 || p.Mean != 2 { // mean 2.5 truncated
		t.Fatalf("%+v", p)
	}
}
