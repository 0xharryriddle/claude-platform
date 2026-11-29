package l7

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
)

// Drainer takes an L7 node out of service without failing requests:
// /healthz turns 503 (L4 stops sending new flows), the node keeps serving for
// Delay, then Shutdown closes the listener, sends HTTP/2 GOAWAY and waits up
// to Window for in-flight streams before cutting them.
type Drainer struct {
	Server        *http.Server
	Gateway       *Gateway
	Delay, Window time.Duration

	draining atomic.Bool
}

// Draining reports whether a drain has started.
func (d *Drainer) Draining() bool { return d.draining.Load() }

// Healthz answers the L4 health check: 200, or 503 once draining.
func (d *Drainer) Healthz(w http.ResponseWriter, _ *http.Request) {
	if d.Draining() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// Drain runs the sequence and returns how many requests were cut at the end
// of the window.
func (d *Drainer) Drain(ctx context.Context) (cut int64, err error) {
	d.draining.Store(true)
	slog.Info("drain started", "delay", d.Delay, "window", d.Window, "inflight", d.Gateway.Inflight())
	select {
	case <-time.After(d.Delay):
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	sctx, cancel := context.WithTimeout(ctx, d.Window)
	defer cancel()
	err = d.Server.Shutdown(sctx)
	if errors.Is(err, context.DeadlineExceeded) {
		cut = d.Gateway.Inflight()
		err = d.Server.Close()
	}
	slog.Info("drain finished", "cut", cut)
	return cut, err
}
