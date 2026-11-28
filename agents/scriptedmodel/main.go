// Command scriptedmodel speaks the Messages API and replays a script, so
// agent tests and demos are deterministic without a capable model.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8090", "address to listen on")
	script := flag.String("script", "demo.json", "JSON array of scripted responses")
	flag.Parse()
	steps, err := LoadScript(*script)
	if err != nil {
		slog.Error("scripted-model: load script", "err", err)
		os.Exit(1)
	}
	srv := &http.Server{Addr: *listen, Handler: NewServer(steps), ReadHeaderTimeout: 5 * time.Second}
	slog.Info("scripted-model listening", "addr", *listen, "steps", len(steps))
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("scripted-model", "err", err)
		os.Exit(1)
	}
}
