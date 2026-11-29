// Command backend serves the fake Messages API (HTTP/1.1 and h2c).
package main

import (
	"flag"
	"log/slog"
	"os"

	"github.com/0xharryriddle/claude-platform/edge/backend"
)

func main() {
	name := flag.String("name", "backend", "name sent back in x-backend")
	listen := flag.String("listen", ":8000", "listen address")
	latency := flag.Duration("latency", 0, "delay before the first byte")
	tokenDelay := flag.Duration("token-delay", 20e6, "delay between streamed tokens")
	errorRate := flag.Float64("error-rate", 0, "fraction of requests answered 500")
	errorStatus := flag.Int("error-status", 500, "status of injected failures (429 adds retry-after)")
	flag.Parse()
	s := &backend.Server{Name: *name}
	s.SetBehaviour(*latency, *tokenDelay, *errorRate)
	s.SetErrorStatus(*errorStatus)
	srv := backend.NewHTTPServer(s)
	srv.Addr = *listen
	slog.Info("backend listening", "name", *name, "addr", *listen)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("backend", "err", err)
		os.Exit(1)
	}
}
