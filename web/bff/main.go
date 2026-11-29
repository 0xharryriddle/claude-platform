// Command bff serves the Client Web UI and proxies its Messages API calls to a
// named target, holding the API key and measuring the upstream leg.
package main

import (
	"embed"
	"flag"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"time"
)

//go:embed all:dist
var dist embed.FS

func main() {
	targetsFile := flag.String("targets", "web/targets.example.json", "targets file")
	listen := flag.String("listen", "127.0.0.1:8090", "listen address")
	flag.Parse()
	data, err := os.ReadFile(*targetsFile)
	if err != nil {
		slog.Error("read targets", "err", err)
		os.Exit(1)
	}
	targets, err := parseConfig(data, os.Getenv)
	if err != nil {
		slog.Error("targets", "err", err)
		os.Exit(1)
	}
	ui, _ := fs.Sub(dist, "dist")
	srv := &http.Server{Addr: *listen, Handler: newHandler(targets, ui), ReadHeaderTimeout: 10 * time.Second}
	slog.Info("bff listening", "addr", *listen, "targets", len(targets))
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("bff", "err", err)
		os.Exit(1)
	}
}
