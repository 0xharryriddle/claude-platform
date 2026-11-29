// Command l7 runs the Edge Layer's L7 gateway: TLS 1.3 on the VIP, Messages
// API routes balanced over backends, and an admin port for /healthz and
// /metrics.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/0xharryriddle/claude-platform/edge/l7"
)

type config struct {
	listen, admin, cert, key, backends, policy string
	drainDelay, drainWindow                    time.Duration
}

func main() {
	var c config
	flag.StringVar(&c.listen, "listen", "10.100.0.1:443", "TLS listen address (the VIP)")
	flag.StringVar(&c.admin, "admin", ":9901", "admin listen address")
	flag.StringVar(&c.cert, "cert", "/certs/edge.pem", "certificate")
	flag.StringVar(&c.key, "key", "/certs/edge-key.pem", "private key")
	flag.StringVar(&c.backends, "backends", "", "backends: name=url,...")
	flag.StringVar(&c.policy, "policy", "p2c", "p2c, random, round-robin or least")
	flag.DurationVar(&c.drainDelay, "drain-delay", 3*time.Second, "keep serving after /healthz turns 503")
	flag.DurationVar(&c.drainWindow, "drain-window", 60*time.Minute, "longest wait for in-flight streams")
	flag.Parse()
	if err := run(c); err != nil {
		slog.Error("l7", "err", err)
		os.Exit(1)
	}
}

func parseBackends(s string) ([]*l7.Backend, error) {
	var out []*l7.Backend
	for _, part := range strings.Split(s, ",") {
		name, raw, ok := strings.Cut(strings.TrimSpace(part), "=")
		u, err := url.Parse(raw)
		if !ok || name == "" || err != nil || u.Host == "" {
			return nil, fmt.Errorf("--backends: bad entry %q (want name=http://host:port)", part)
		}
		out = append(out, &l7.Backend{Name: name, URL: u})
	}
	return out, nil
}

func run(c config) error {
	bs, err := parseBackends(c.backends)
	if err != nil {
		return err
	}
	policy, err := l7.NewPolicy(c.policy, rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())))
	if err != nil {
		return err
	}
	pool := &l7.Pool{Backends: bs, Policy: policy, Outlier: &l7.Outlier{}}
	gw := &l7.Gateway{Pool: pool, Transport: l7.NewTransport()}
	srv := &http.Server{
		Addr:              c.listen,
		Handler:           gw,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"h2", "http/1.1"}},
	}
	drainer := &l7.Drainer{Server: srv, Gateway: gw, Delay: c.drainDelay, Window: c.drainWindow}
	admin := http.NewServeMux()
	admin.HandleFunc("/healthz", drainer.Healthz)
	admin.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "edge_l7_inflight %d\nedge_l7_response_bytes_total %d\n", gw.Inflight(), gw.BytesSent())
		avail := map[*l7.Backend]bool{}
		for _, b := range pool.Available() {
			avail[b] = true
		}
		for _, b := range pool.Backends {
			fmt.Fprintf(w, "edge_l7_backend_inflight{backend=%q} %d\n", b.Name, b.Inflight())
			fmt.Fprintf(w, "edge_l7_backend_available{backend=%q} %d\n", b.Name, map[bool]int{false: 0, true: 1}[avail[b]])
		}
	})
	go func() {
		if err := http.ListenAndServe(c.admin, admin); err != nil {
			slog.Error("admin", "err", err)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go l7.RunHealth(ctx, pool, &http.Client{Timeout: 500 * time.Millisecond}, time.Second)
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServeTLS(c.cert, c.key) }()
	slog.Info("l7 listening", "addr", c.listen, "policy", c.policy, "backends", len(bs))
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		stop() // a second signal kills the process
		_, err := drainer.Drain(context.Background())
		return err
	}
}
