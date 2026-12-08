// Package testdb gives integration tests a clean, real Postgres.
//
//	docker compose up -d --wait && goose up
//
// Tests are skipped when DATABASE_URL is not set.
package testdb

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const lockKey = 727001

// Pool connects, and empties every table. The journal tables refuse TRUNCATE
// (M2), so the guard is switched off for the length of the cleanup only.
func Pool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Go runs the test packages in parallel, and they share one database.
	// A session lock makes each test own the database until it finishes.
	lock, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		lock.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, lockKey)
		lock.Release()
	})
	if err := Reset(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// Reset empties every table and restarts the ids.
func Reset(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for _, stmt := range []string{
		`ALTER TABLE journal_entries DISABLE TRIGGER journal_entries_no_truncate`,
		`ALTER TABLE journal_lines DISABLE TRIGGER journal_lines_no_truncate`,
		`TRUNCATE api_keys, halted_assets, reconciliations, outbox, executions, broker_orders, orders, batches,
			journal_lines, journal_entries, balances, accounts RESTART IDENTITY CASCADE`,
		`ALTER TABLE journal_entries ENABLE TRIGGER journal_entries_no_truncate`,
		`ALTER TABLE journal_lines ENABLE TRIGGER journal_lines_no_truncate`,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// AppPool is a second pool that acts as the limited role the running program
// uses (kusoor_app). Call it after Pool, which holds the database lock.
func AppPool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE kusoor_app")
		return err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
