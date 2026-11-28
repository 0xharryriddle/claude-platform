package db

import (
	"context"
	"testing"

	"platform/agents/shared/testenv"
)

func TestMigrateIdempotent(t *testing.T) {
	url := testenv.DatabaseURL(t)
	ctx := context.Background()
	pool, err := Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema := testenv.FreshSchema("t_migrate")
	steps := []string{
		"CREATE TABLE {schema}.items (id int PRIMARY KEY)",
		"INSERT INTO {schema}.items VALUES (1)",
	}
	for range 2 {
		if err := Migrate(ctx, pool, schema, steps); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".items").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
	var versions int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".migrations").Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 2 {
		t.Fatalf("versions = %d, want 2", versions)
	}
}

func TestMigrateRejectsBadSchema(t *testing.T) {
	if err := Migrate(context.Background(), nil, "x; DROP TABLE y", nil); err == nil {
		t.Fatal("unsafe schema name accepted")
	}
}
