// Command agentd serves the Managed Agents API and runs the worker pool.
//
//	agentd serve [flags]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"

	"platform/agents/agentd/api"
	"platform/agents/agentd/eventlog"
	"platform/agents/agentd/loop"
	"platform/agents/agentd/model"
	"platform/agents/agentd/sandbox"
	"platform/agents/agentd/worker"
	"platform/agents/shared/config"
	"platform/agents/shared/db"
	"platform/agents/shared/otelx"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "serve" {
		fmt.Fprintln(os.Stderr, "usage: agentd serve [flags]")
		os.Exit(2)
	}
	if err := serve(os.Args[2:]); err != nil {
		slog.Error("agentd", "err", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:8200", "address to listen on")
	schema := fs.String("schema", "agents", "event log schema")
	sbKind := fs.String("sandbox", "docker", "sandbox driver: docker or memory")
	image := fs.String("sandbox-image", "agents-sandbox", "sandbox image")
	network := fs.String("sandbox-network", "platform_sandbox-net", "internal network shared with egress")
	caFile := fs.String("ca-file", "ca/ca.pem", "development CA the sandbox trusts")
	warm := fs.Int("warm", 2, "pre-started sandbox containers")
	modelURL := fs.String("model-url", "http://127.0.0.1:8090", "Messages API base URL")
	modelName := fs.String("model", "scripted", "model name sent to the Messages API")
	proxyURL := fs.String("proxy-url", "http://egress:8300", "egress proxy as seen from the sandbox")
	devKeys := fs.String("dev-keys", "", "key=org,... instead of the auth service")
	authAddr := fs.String("auth-addr", "127.0.0.1:8101", "Messages API Layer auth service (gRPC)")
	workers := fs.Int("workers", 4, "concurrent turns")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	key := []byte(os.Getenv("AGENTS_TOKEN_KEY"))
	if len(key) < 32 {
		return errors.New("AGENTS_TOKEN_KEY must be at least 32 bytes")
	}
	pool, err := db.Connect(ctx, config.Env("DATABASE_URL", "postgres://platform:platform@127.0.0.1:5432/platform"))
	if err != nil {
		return err
	}
	defer pool.Close()
	log := eventlog.NewPostgres(pool, *schema)
	if err := log.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	shutdown, err := otelx.Setup(ctx, "agentd", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if err != nil {
		return err
	}
	defer func() { _ = shutdown(context.Background()) }()

	var sb sandbox.Sandbox
	switch *sbKind {
	case "memory":
		sb = sandbox.NewMemory(nil)
	case "docker":
		d := sandbox.NewDocker(sandbox.DockerConfig{Image: *image, Network: *network, CAFile: *caFile, Warm: *warm})
		if err := d.Warmup(ctx); err != nil {
			return fmt.Errorf("sandbox warmup: %w", err)
		}
		defer d.Close(context.Background())
		sb = d
	default:
		return fmt.Errorf("unknown sandbox %q", *sbKind)
	}

	var verifier api.Verifier
	if *devKeys != "" {
		if verifier, err = api.ParseDevKeys(*devKeys); err != nil {
			return err
		}
	} else if verifier, err = api.NewGRPCVerifier(*authAddr); err != nil {
		return err
	}

	const leaseTTL = 10 * time.Second
	runner := &loop.Runner{
		Log:      log,
		Model:    &model.Client{BaseURL: *modelURL, APIKey: os.Getenv("MODEL_API_KEY"), Model: *modelName},
		Sandbox:  sb,
		Limits:   loop.DefaultLimits,
		Tracer:   otel.Tracer("agentd"),
		TokenKey: key,
		LeaseTTL: leaseTTL,
		ProxyURL: *proxyURL,
	}
	host, _ := os.Hostname()
	wp := &worker.Pool{Log: log, Runner: runner, Owner: fmt.Sprintf("%s-%d", host, os.Getpid()), Size: *workers, LeaseTTL: leaseTTL}
	poolDone := make(chan error, 1)
	go func() { poolDone <- wp.Run(ctx) }()

	srv := &http.Server{Addr: *listen, ReadHeaderTimeout: 10 * time.Second, Handler: (&api.Server{
		Log: log, Sandbox: sb, Verifier: verifier,
		VaultURL: config.Env("VAULT_URL", "http://127.0.0.1:8320"), VaultToken: os.Getenv("VAULT_AGENTD_TOKEN"),
	}).Handler()}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("agentd listening", "addr", *listen, "sandbox", *sbKind, "model", *modelURL)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return <-poolDone
}
