package main

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"platform/agents/shared/db"
)

// Store persists sealed secrets and the audit of reads.
type Store interface {
	Put(ctx context.Context, orgID, integration string, s Sealed) error
	Get(ctx context.Context, orgID, integration string) (Sealed, bool, error)
	RecordRead(ctx context.Context, orgID, integration string) error
}

var migrations = []string{
	`CREATE TABLE {schema}.secrets (
		org_id text NOT NULL,
		integration text NOT NULL,
		key_id text NOT NULL,
		nonce bytea NOT NULL,
		ciphertext bytea NOT NULL,
		updated_at timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (org_id, integration))`,
	`CREATE TABLE {schema}.reads (
		id bigserial PRIMARY KEY,
		org_id text NOT NULL,
		integration text NOT NULL,
		at timestamptz NOT NULL DEFAULT now())`,
}

type PostgresStore struct {
	pool   *pgxpool.Pool
	schema string
}

func NewPostgresStore(pool *pgxpool.Pool, schema string) *PostgresStore {
	return &PostgresStore{pool: pool, schema: schema}
}

func (p *PostgresStore) Migrate(ctx context.Context) error {
	return db.Migrate(ctx, p.pool, p.schema, migrations)
}

func (p *PostgresStore) q(sql string) string { return strings.ReplaceAll(sql, "{s}", p.schema) }

func (p *PostgresStore) Put(ctx context.Context, orgID, integration string, s Sealed) error {
	_, err := p.pool.Exec(ctx, p.q(`INSERT INTO {s}.secrets (org_id, integration, key_id, nonce, ciphertext)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (org_id, integration) DO UPDATE
		SET key_id = $3, nonce = $4, ciphertext = $5, updated_at = now()`),
		orgID, integration, s.KeyID, s.Nonce, s.Ciphertext)
	return err
}

func (p *PostgresStore) Get(ctx context.Context, orgID, integration string) (Sealed, bool, error) {
	var s Sealed
	err := p.pool.QueryRow(ctx, p.q(`SELECT key_id, nonce, ciphertext FROM {s}.secrets
		WHERE org_id = $1 AND integration = $2`), orgID, integration).Scan(&s.KeyID, &s.Nonce, &s.Ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return Sealed{}, false, nil
	}
	return s, err == nil, err
}

func (p *PostgresStore) RecordRead(ctx context.Context, orgID, integration string) error {
	_, err := p.pool.Exec(ctx, p.q(`INSERT INTO {s}.reads (org_id, integration) VALUES ($1, $2)`), orgID, integration)
	return err
}
