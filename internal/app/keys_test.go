package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"kusoor/internal/broker"
	"kusoor/internal/engine"
	"kusoor/internal/testdb"
)

func TestKeyWorksAndIsStoredOnlyAsHash(t *testing.T) {
	a, _ := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	id, key, err := a.CreateAPIKey(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if uid, err := a.Authenticate(ctx, key); err != nil || uid != 7 {
		t.Fatalf("authenticate: %d %v", uid, err)
	}
	var n int
	_ = a.Pool.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE position($1::bytea in key_hash) > 0 OR encode(key_hash,'hex') = $2`, []byte(key), key).Scan(&n)
	if n != 0 {
		t.Fatal("the plain key must not be stored")
	}
	_, key2, _ := a.CreateAPIKey(ctx, 7)
	if key2 == key {
		t.Fatal("two keys must differ")
	}
	if err := a.RevokeAPIKey(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, key); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked key: %v", err)
	}
	if err := a.RevokeAPIKey(ctx, id); !errors.Is(err, ErrNoKey) {
		t.Fatalf("second revoke: %v", err)
	}
	if uid, err := a.Authenticate(ctx, key2); err != nil || uid != 7 {
		t.Fatal("another key must still work")
	}
}

func TestBadKeysAreRefused(t *testing.T) {
	a, _ := setup(t, broker.Faults{}, 1)
	for _, k := range []string{"", "x", "ksr_short", "ksr_" + strings.Repeat("a", 60), strings.Repeat("z", 500)} {
		if _, err := a.Authenticate(context.Background(), k); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("key %.12q: %v", k, err)
		}
	}
	if _, _, err := a.CreateAPIKey(context.Background(), 0); !errors.Is(err, ErrBadOrder) {
		t.Fatalf("user 0: %v", err)
	}
}

// The running program uses a role that cannot rewrite history.
func TestAppRoleCannotChangeHistoryButDoesTheWork(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	a.Pool = testdb.AppPool(t)
	cleanFlow(t, a, f) // deposits, orders, batch, relay, settlement: all under the limited role
	for _, c := range []struct{ name, sql string }{
		{"update journal", `UPDATE journal_lines SET amount = amount + 1`},
		{"delete journal", `DELETE FROM journal_lines`},
		{"update entries", `UPDATE journal_entries SET kind = 'x'`},
		{"update reconciliations", `UPDATE reconciliations SET diff = 0`},
		{"delete orders", `DELETE FROM orders`},
		{"truncate", `TRUNCATE journal_lines CASCADE`},
		{"rewrite a key", `UPDATE api_keys SET user_id = 99`},
		{"drop table", `DROP TABLE orders`},
		{"create table", `CREATE TABLE evil (id int)`},
		{"drop trigger", `DROP TRIGGER journal_lines_append_only ON journal_lines`},
		{"disable trigger", `ALTER TABLE journal_lines DISABLE TRIGGER ALL`},
		{"disable balance check", `ALTER TABLE journal_lines DISABLE TRIGGER journal_lines_balanced`},
		{"drop balance check", `DROP TRIGGER journal_lines_balanced ON journal_lines`},
		{"replace balance check", `CREATE OR REPLACE FUNCTION check_entries_balanced() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`},
		{"unbalanced entry", `WITH e AS (INSERT INTO journal_entries (kind, idempotency_key) VALUES ('bad', 'bad-app') RETURNING id)
			INSERT INTO journal_lines (entry_id, account_id, asset, amount) SELECT id, 1, 'EGP', 5 FROM e`},
	} {
		if _, err := a.Pool.Exec(ctx, c.sql); err == nil {
			t.Errorf("%s should be refused for the app role", c.name)
		}
	}
	res := reconcile(t, a)
	for _, r := range res.Rows {
		if r.Status != "match" {
			t.Fatalf("%s is %s under the app role", r.Asset, r.Status)
		}
	}
	if _, err := a.PlaceOrder(ctx, 1, "again", engine.Buy, "COMI", 1000); err != nil {
		t.Fatal(err)
	}
}
