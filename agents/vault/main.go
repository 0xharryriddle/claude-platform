// Command vault is the Managed Agents Layer's secret store: AES-256-GCM
// encrypted credentials, written by agentd and readable only by egress.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"platform/agents/shared/config"
	"platform/agents/shared/db"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8320", "address to listen on")
	flag.Parse()
	if err := run(*listen); err != nil {
		slog.Error("vault", "err", err)
		os.Exit(1)
	}
}

func run(listen string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	key, err := LoadKey(os.Getenv("VAULT_MASTER_KEY"))
	if err != nil {
		return err
	}
	pool, err := db.Connect(ctx, config.Env("DATABASE_URL", "postgres://platform:platform@127.0.0.1:5432/platform"))
	if err != nil {
		return err
	}
	defer pool.Close()
	store := NewPostgresStore(pool, "vault")
	if err := store.Migrate(ctx); err != nil {
		return err
	}
	srv := &http.Server{Addr: listen, Handler: NewServer(store, key, os.Getenv("VAULT_AGENTD_TOKEN"), os.Getenv("VAULT_EGRESS_TOKEN")),
		ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	slog.Info("vault listening", "addr", listen)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}
