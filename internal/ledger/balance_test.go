package ledger_test

import (
	"fmt"
	"testing"
	"time"

	"kusoor/internal/ledger"
)

// M9.1: invariant 1 is checked once per insert statement, over every entry the
// statement touched. A statement that leaves an entry unbalanced fails at once,
// not at commit.

func TestUnbalancedStatementIsRefusedAtOnce(t *testing.T) {
	e := newEnv(t)
	u := e.user(t, 1)
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO journal_entries (kind, idempotency_key) VALUES ('t', 'once') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO journal_lines (entry_id, account_id, asset, amount) VALUES ($1, $2, 'EGP', 5)`, id, u); err == nil {
		t.Fatal("an insert that leaves the entry unbalanced should fail in the same statement")
	}
}

// Writing an entry over two statements is refused, even if the second one
// would balance it: the first statement already leaves it unbalanced.
func TestEntrySplitAcrossStatementsIsRefused(t *testing.T) {
	e := newEnv(t)
	b, u := e.broker(t), e.user(t, 1)
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO journal_entries (kind, idempotency_key) VALUES ('t', 'split') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	_, first := tx.Exec(ctx, `INSERT INTO journal_lines (entry_id, account_id, asset, amount) VALUES ($1, $2, 'EGP', -5)`, id, b)
	if first == nil {
		_, _ = tx.Exec(ctx, `INSERT INTO journal_lines (entry_id, account_id, asset, amount) VALUES ($1, $2, 'EGP', 5)`, id, u)
		if err := tx.Commit(ctx); err == nil {
			t.Fatal("an entry written over two statements was accepted")
		}
		t.Fatal("the first half of the entry should fail on its own statement")
	}
}

// A line whose asset differs from its account's asset is refused, even when
// the entry balances per asset.
func TestLineAssetMustMatchItsAccount(t *testing.T) {
	e := newEnv(t)
	u := e.user(t, 1)
	uid := int64(1)
	stock, err := ledger.Account(ctx, e.q, ledger.OwnerUser, &uid, "COMI")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.pool.Exec(ctx, `WITH en AS (INSERT INTO journal_entries (kind, idempotency_key) VALUES ('t', 'asset') RETURNING id)
		INSERT INTO journal_lines (entry_id, account_id, asset, amount)
		SELECT id, a, 'COMI', x FROM en, (VALUES ($1::bigint, 5::bigint), ($2::bigint, -5::bigint)) v(a, x)`, u, stock)
	if err == nil {
		t.Fatal("a COMI line on a cash account should be refused")
	}
	if e.count(t, "journal_entries") != 0 {
		t.Fatal("nothing should be stored")
	}
}

// The reason for M9.1: an entry with N lines used to cost N*N row reads, so
// four times the lines took about sixteen times as long (10,000 orders: about
// 15 minutes). Now Post grows with N: four times the lines must take well
// under eight times as long. The entries are shaped like a settlement, with a
// different account on every line. A ratio, not a fixed time, so a slow
// machine still passes.
func TestPostGrowsLinearlyWithLines(t *testing.T) {
	e := newEnv(t)
	b := e.broker(t)
	small := e.timeSwap(t, b, 1, 2_000)
	big := e.timeSwap(t, b, 2, 8_000)
	ratio := float64(big) / float64(small)
	t.Logf("4,000 lines %s, 16,000 lines %s, ratio %.1f (linear about 4, quadratic about 16)", small, big, ratio)
	if ratio > 8 {
		t.Fatalf("4x the lines took %.1fx as long; posting is not linear", ratio)
	}
	e.checkJournal(t)
}

// timeSwap makes 2*pairs user accounts in one statement, funds the first half
// with 1 piastre each, then times one entry that moves each piastre to a
// partner account: 2*pairs lines, every one on its own account.
func (e *env) timeSwap(t *testing.T, broker int64, run, pairs int) time.Duration {
	t.Helper()
	rows, err := e.pool.Query(ctx, `WITH a AS (
			INSERT INTO accounts (owner_type, user_id, asset)
			SELECT 'user', $1::bigint * 1000000 + g, 'EGP' FROM generate_series(1, $2::int) g RETURNING id),
		b AS (INSERT INTO balances (account_id, owner_type) SELECT id, 'user' FROM a RETURNING account_id)
		SELECT account_id FROM b ORDER BY account_id`, run, 2*pairs)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if rows.Err() != nil || len(ids) != 2*pairs {
		t.Fatalf("made %d accounts (%v)", len(ids), rows.Err())
	}
	fund := []ledger.Line{{AccountID: broker, Asset: ledger.Cash, Amount: -int64(pairs)}}
	swap := make([]ledger.Line, 0, 2*pairs)
	for i := range pairs {
		from, to := ids[i], ids[pairs+i]
		fund = append(fund, ledger.Line{AccountID: from, Asset: ledger.Cash, Amount: 1})
		swap = append(swap,
			ledger.Line{AccountID: from, Asset: ledger.Cash, Amount: -1},
			ledger.Line{AccountID: to, Asset: ledger.Cash, Amount: 1})
	}
	if _, err := e.post(ledger.Entry{Kind: "fund", Key: fmt.Sprintf("fund-%d", run), Lines: fund}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := e.post(ledger.Entry{Kind: "swap", Key: fmt.Sprintf("swap-%d", run), Lines: swap}); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	if avail, _ := e.bal(t, ids[2*pairs-1]); avail != 1 {
		t.Fatalf("last receiver has %d, want 1", avail)
	}
	return took
}
