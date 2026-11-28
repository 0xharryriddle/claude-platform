// Package db connects to Postgres and runs per-schema migrations.
package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Connect opens a connection pool.
func Connect(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return pool, nil
}

// Migrate applies steps in order inside schema; "{schema}" in a step is
// replaced by the schema name. Each step runs in its own transaction and is
// recorded in <schema>.migrations, so applied steps are skipped next time.
func Migrate(ctx context.Context, pool *pgxpool.Pool, schema string, steps []string) error {
	if !validIdent(schema) {
		return fmt.Errorf("invalid schema name %q", schema)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(
		"CREATE SCHEMA IF NOT EXISTS %[1]s; CREATE TABLE IF NOT EXISTS %[1]s.migrations (version int PRIMARY KEY)",
		schema)); err != nil {
		return err
	}
	for version, step := range steps {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		var done bool
		err = tx.QueryRow(ctx, fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s.migrations WHERE version = $1)", schema), version).Scan(&done)
		if err == nil && !done {
			if _, err = tx.Exec(ctx, strings.ReplaceAll(step, "{schema}", schema)); err == nil {
				_, err = tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s.migrations VALUES ($1)", schema), version)
			}
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migration %s#%d: %w", schema, version, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Schema names are interpolated into SQL, so only [a-z0-9_] is accepted.
func validIdent(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}
