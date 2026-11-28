// Command fakeapi is a small GitHub-like API used as the "external service"
// agents reach through the egress proxy.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8310", "address to listen on")
	tokens := flag.String("token", os.Getenv("FAKEAPI_TOKENS"), "comma-separated accepted bearer tokens")
	delay := flag.Duration("delay", 0, "hold each new issue's reply this long after recording it")
	flag.Parse()
	if *tokens == "" {
		slog.Error("fakeapi: at least one --token is required")
		os.Exit(1)
	}
	server := NewServer(strings.Split(*tokens, ","))
	server.Delay = *delay
	srv := &http.Server{Addr: *listen, Handler: server, ReadHeaderTimeout: 5 * time.Second}
	slog.Info("fakeapi listening", "addr", *listen)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("fakeapi", "err", err)
		os.Exit(1)
	}
}
