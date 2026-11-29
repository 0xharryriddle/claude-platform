package l7

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestHealthMarksDownAndUp(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && healthy.Load() {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(500)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p, _ := NewPolicy("p2c", rnd())
	pool := &Pool{Backends: []*Backend{{Name: "b1", URL: u}}, Policy: p}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go RunHealth(ctx, pool, &http.Client{Timeout: 200 * time.Millisecond}, 10*time.Millisecond)

	wait := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for len(pool.Available()) != want {
			if time.Now().After(deadline) {
				t.Fatalf("available %d, want %d", len(pool.Available()), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	wait(1)
	healthy.Store(false)
	wait(0)
	healthy.Store(true)
	wait(1)
}
