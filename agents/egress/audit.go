package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AuditEntry describes one outbound request. Bodies are never recorded.
type AuditEntry struct {
	SessionID string
	Method    string
	Host      string
	Path      string
	Status    int
	Bytes     int64
	Duration  time.Duration
	// allowed, denied_token, denied_allowlist, denied_ssrf, vault_unavailable, upstream_error
	Decision string
}

type Auditor interface {
	Record(ctx context.Context, e AuditEntry)
}

type PostgresAuditor struct {
	pool   *pgxpool.Pool
	schema string
}

func (a PostgresAuditor) Record(ctx context.Context, e AuditEntry) {
	var sid any
	if e.SessionID != "" {
		sid = e.SessionID
	}
	_, err := a.pool.Exec(context.WithoutCancel(ctx), "INSERT INTO "+a.schema+`.audit
		(session_id, method, host, path, status, bytes, duration_ms, decision) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		sid, e.Method, e.Host, e.Path, e.Status, e.Bytes, e.Duration.Milliseconds(), e.Decision)
	if err != nil {
		slog.Error("egress: audit write failed", "err", err, "decision", e.Decision, "host", e.Host)
	}
}
