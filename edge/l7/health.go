package l7

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/0xharryriddle/claude-platform/edge/health"
)

// RunHealth checks GET /healthz on every backend each interval until ctx ends;
// two failures take a backend out, two successes bring it back. Backends start
// healthy.
func RunHealth(ctx context.Context, p *Pool, client *http.Client, interval time.Duration) {
	trackers := make([]health.Tracker, len(p.Backends))
	for i := range trackers {
		trackers[i].Observe(true)
		trackers[i].Observe(true)
	}
	tk := time.NewTicker(interval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		for i, b := range p.Backends {
			up, changed := trackers[i].Observe(check(ctx, client, b))
			if changed {
				b.down.Store(!up)
				slog.Info("backend health", "backend", b.Name, "up", up)
			}
		}
	}
}

func check(ctx context.Context, client *http.Client, b *Backend) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL.JoinPath("/healthz").String(), nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
