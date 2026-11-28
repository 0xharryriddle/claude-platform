// Command egress is the only way out of an agent sandbox: a TLS-terminating
// forward proxy that authenticates the sandbox, enforces the session's
// allowlist, injects credentials and audits every request.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"platform/agents/shared/config"
	"platform/agents/shared/db"
	"platform/agents/shared/otelx"
	"platform/agents/shared/session"
)

type kv map[string]string

func (m kv) String() string { return fmt.Sprint(map[string]string(m)) }
func (m kv) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok {
		return errors.New("want key=value")
	}
	m[strings.ToLower(k)] = v
	return nil
}

func main() {
	if err := run(); err != nil {
		slog.Error("egress", "err", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "0.0.0.0:8300", "address to listen on")
	caCert := flag.String("ca-cert", "ca/ca.pem", "development CA certificate")
	caKey := flag.String("ca-key", "ca/ca.key", "development CA key")
	schema := flag.String("schema", "agents", "schema holding sessions and audit")
	upstreams := kv{}
	flag.Var(upstreams, "upstream", "host=baseURL mapping (repeatable), e.g. fakeapi.local=http://fakeapi:8310")
	integrations := kv{}
	flag.Var(integrations, "integration", "host=integration whose credential is injected (repeatable), e.g. fakeapi.local=fakeapi")
	var exceptions []netip.Prefix
	flag.Func("allow-private", "CIDR exempt from the SSRF guard (repeatable; development only)", func(s string) error {
		p, err := netip.ParsePrefix(s)
		exceptions = append(exceptions, p)
		return err
	})
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	key := []byte(os.Getenv("AGENTS_TOKEN_KEY"))
	if len(key) < 32 {
		return errors.New("AGENTS_TOKEN_KEY must be at least 32 bytes")
	}
	ca, caSigner, err := LoadCA(*caCert, *caKey)
	if err != nil {
		return fmt.Errorf("load CA: %w", err)
	}
	pool, err := db.Connect(ctx, config.Env("DATABASE_URL", "postgres://platform:platform@127.0.0.1:5432/platform"))
	if err != nil {
		return err
	}
	defer pool.Close()
	shutdown, err := otelx.Setup(ctx, "egress", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if err != nil {
		return err
	}
	defer func() { _ = shutdown(context.Background()) }()

	handler := NewProxy(ProxyConfig{
		TokenKey:  key,
		Sessions:  PostgresSessions(pool, *schema),
		Certs:     NewCertCache(ca, caSigner),
		Upstreams: upstreams,
		Transport: GuardedTransport(Guard{Exceptions: exceptions}),
		Audit:     PostgresAuditor{pool: pool, schema: *schema},
		Inject: InjectFrom(NewVaultClient(config.Env("VAULT_URL", "http://vault:8320"), os.Getenv("VAULT_EGRESS_TOKEN"), time.Minute),
			integrations),
	})
	srv := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	slog.Info("egress listening", "addr", *listen, "upstreams", upstreams)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// PostgresSessions reads a session's org and config (egress has read-only use).
func PostgresSessions(pool *pgxpool.Pool, schema string) SessionLookup {
	return func(ctx context.Context, id string) (string, session.Config, error) {
		var org string
		var raw []byte
		err := pool.QueryRow(ctx, "SELECT org_id, config FROM "+schema+".sessions WHERE id::text = $1", id).Scan(&org, &raw)
		if err != nil {
			return "", session.Config{}, err
		}
		var cfg session.Config
		return org, cfg, json.Unmarshal(raw, &cfg)
	}
}
