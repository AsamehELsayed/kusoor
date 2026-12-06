package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"pgregory.net/rapid"

	"kusoor/internal/db"
	"kusoor/internal/ledger"
	"kusoor/internal/testdb"
)

var ctx = context.Background()

// ---- unit tests: no database ----------------------------------------------

func TestPostRejectsBadEntriesBeforeTouchingTheDatabase(t *testing.T) {
	line := func(acct, amount, used int64) ledger.Line {
		return ledger.Line{AccountID: acct, Asset: "EGP", Amount: amount, Used: used}
	}
	cases := []struct {
		name  string
		lines []ledger.Line
		want  error
	}{
		{"unbalanced", []ledger.Line{line(1, 5, 0), line(2, -4, 0)}, ledger.ErrUnbalanced},
		{"empty", nil, ledger.ErrInvalid},
		{"all zero", []ledger.Line{line(1, 0, 0), line(2, 0, 0)}, ledger.ErrInvalid},
		{"negative used", []ledger.Line{line(1, 5, 0), line(2, -5, -1)}, ledger.ErrInvalid},
		// MaxInt64 + MaxInt64 + 2 wraps around to exactly 0 in int64.
		{"sum that wraps to zero", []ledger.Line{line(1, math.MaxInt64, 0), line(2, math.MaxInt64, 0), line(3, 2, 0)}, ledger.ErrOverflow},
	}
	for _, c := range cases {
		_, err := ledger.Post(ctx, nil, ledger.Entry{Kind: "t", Key: c.name, Lines: c.lines})
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
}

func TestReserveRejectsNonPositiveAmounts(t *testing.T) {
	for _, amt := range []int64{0, -1, math.MinInt64} {
		if err := ledger.Reserve(ctx, nil, 1, amt); !errors.Is(err, ledger.ErrInvalid) {
			t.Errorf("Reserve(%d): err = %v", amt, err)
		}
	}
}

// ---- integration tests: real Postgres --------------------------------------

// tb is the part of testing.TB that both *testing.T and *rapid.T have.
type tb interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

type env struct {
	pool *pgxpool.Pool
	q    *db.Queries
}

func newEnv(t testing.TB) *env {
	pool := testdb.Pool(t)
	return &env{pool: pool, q: db.New(pool)}
}

func (e *env) user(t tb, id int64) int64 {
	t.Helper()
	a, err := ledger.Account(ctx, e.q, ledger.OwnerUser, &id, ledger.Cash)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (e *env) broker(t tb) int64 {
	t.Helper()
	a, err := ledger.Account(ctx, e.q, ledger.OwnerBroker, nil, ledger.Cash)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (e *env) post(entry ledger.Entry) (int64, error) {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	id, err := ledger.Post(ctx, tx, entry)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

func (e *env) reverse(entryID int64, key string) (int64, error) {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	id, err := ledger.Reverse(ctx, tx, entryID, key)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

func (e *env) fund(t tb, brokerAcct, userAcct, amount int64, key string) int64 {
	t.Helper()
	id, err := e.post(transfer(key, brokerAcct, userAcct, amount))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func transfer(key string, from, to, amount int64) ledger.Entry {
	return ledger.Entry{Kind: "transfer", Key: key, Lines: []ledger.Line{
		{AccountID: from, Asset: ledger.Cash, Amount: -amount},
		{AccountID: to, Asset: ledger.Cash, Amount: amount},
	}}
}

func (e *env) bal(t tb, acct int64) (avail, reserved int64) {
	t.Helper()
	b, err := e.q.GetBalance(ctx, acct)
	if err != nil {
		t.Fatal(err)
	}
	return b.Available, b.Reserved
}

func (e *env) checkJournal(t tb) {
	t.Helper()
	if bad, err := e.q.UnbalancedAssets(ctx); err != nil || len(bad) > 0 {
		t.Fatalf("invariant 1: unbalanced assets %v (%v)", bad, err)
	}
	if bad, err := e.q.DriftedBalances(ctx); err != nil || len(bad) > 0 {
		t.Fatalf("balances drifted from the journal: %v (%v)", bad, err)
	}
}

func (e *env) count(t tb, table string) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPostUpdatesBalancesToMatchTheJournal(t *testing.T) {
	e := newEnv(t)
	b, u := e.broker(t), e.user(t, 1)
	e.fund(t, b, u, 1000, "f1")
	if a, r := e.bal(t, u); a != 1000 || r != 0 {
		t.Fatalf("user has %d/%d, want 1000/0", a, r)
	}
	if a, _ := e.bal(t, b); a != -1000 {
		t.Fatalf("broker has %d, want -1000", a)
	}
	e.checkJournal(t)
}

func TestSameKeyIsPostedOnce(t *testing.T) {
	e := newEnv(t)
	b, u := e.broker(t), e.user(t, 1)
	e.fund(t, b, u, 1000, "f1")
	_, err := e.post(transfer("f1", b, u, 1000))
	if !errors.Is(err, ledger.ErrDuplicate) {
		t.Fatalf("err = %v, want ErrDuplicate", err)
	}
	if a, _ := e.bal(t, u); a != 1000 {
		t.Fatalf("balance changed to %d after a duplicate", a)
	}
	e.checkJournal(t)
}

func TestOverdraftIsRefusedWithErrInsufficient(t *testing.T) {
	e := newEnv(t)
	b, u, v := e.broker(t), e.user(t, 1), e.user(t, 2)
	e.fund(t, b, u, 100, "f1")
	before := e.count(t, "journal_entries")
	_, err := e.post(transfer("t1", u, v, 101))
	if !errors.Is(err, ledger.ErrInsufficient) {
		t.Fatalf("err = %v, want ErrInsufficient", err)
	}
	if e.count(t, "journal_entries") != before {
		t.Fatal("a refused entry left a row in the journal")
	}
	if a, _ := e.bal(t, v); a != 0 {
		t.Fatalf("receiver got %d from a refused entry", a)
	}
}

func TestUsingMoreThanReservedRollsBackTheWholeEntry(t *testing.T) {
	e := newEnv(t)
	b, u, v := e.broker(t), e.user(t, 1), e.user(t, 2)
	e.fund(t, b, u, 1000, "f1")
	if err := ledger.Reserve(ctx, e.q, u, 300); err != nil {
		t.Fatal(err)
	}
	entry := transfer("t1", u, v, 100)
	entry.Lines[0].Used = 301 // only 300 is reserved
	if _, err := e.post(entry); err == nil {
		t.Fatal("using more than the reservation should fail")
	}
	if a, r := e.bal(t, u); a != 700 || r != 300 {
		t.Fatalf("user has %d/%d, want 700/300", a, r)
	}
	if e.count(t, "journal_entries") != 1 {
		t.Fatal("a failed entry left a row in the journal")
	}
	e.checkJournal(t)
}

func TestReservationIsSpentAndTheRestIsReturned(t *testing.T) {
	e := newEnv(t)
	b, u, h := e.broker(t), e.user(t, 1), e.user(t, 2)
	e.fund(t, b, u, 1000, "f1")
	if err := ledger.Reserve(ctx, e.q, u, 400); err != nil {
		t.Fatal(err)
	}
	entry := transfer("t1", u, h, 399)
	entry.Lines[0].Used = 400
	if _, err := e.post(entry); err != nil {
		t.Fatal(err)
	}
	if a, r := e.bal(t, u); a != 601 || r != 0 {
		t.Fatalf("user has %d/%d, want 601/0", a, r)
	}
	e.checkJournal(t)
}

func TestReverseUndoesAnEntryWithoutTouchingTheOriginal(t *testing.T) {
	e := newEnv(t)
	b, u := e.broker(t), e.user(t, 1)
	orig := e.fund(t, b, u, 1000, "f1")

	rev, err := e.reverse(orig, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := e.bal(t, u); a != 0 {
		t.Fatalf("user has %d after reversal, want 0", a)
	}
	if a, _ := e.bal(t, b); a != 0 {
		t.Fatalf("broker has %d after reversal, want 0", a)
	}
	// The original lines are still there, unchanged, and the reversal points at them.
	var lines int
	var sum int64
	if err := e.pool.QueryRow(ctx, `SELECT count(*), sum(amount) FROM journal_lines WHERE entry_id = $1`, orig).Scan(&lines, &sum); err != nil {
		t.Fatal(err)
	}
	if lines != 2 || sum != 0 {
		t.Fatalf("original now has %d lines summing to %d", lines, sum)
	}
	var reverses int64
	if err := e.pool.QueryRow(ctx, `SELECT reverses_id FROM journal_entries WHERE id = $1`, rev).Scan(&reverses); err != nil || reverses != orig {
		t.Fatalf("reversal points at %d (%v), want %d", reverses, err, orig)
	}
	e.checkJournal(t)

	// The same entry cannot be reversed twice, and a replay of the same key is a duplicate.
	if _, err := e.reverse(orig, "r2"); !errors.Is(err, ledger.ErrAlreadyReversed) {
		t.Fatalf("second reversal: err = %v, want ErrAlreadyReversed", err)
	}
	if _, err := e.reverse(orig, "r1"); !errors.Is(err, ledger.ErrDuplicate) {
		t.Fatalf("replayed reversal: err = %v, want ErrDuplicate", err)
	}
	// Reversing the reversal puts everything back.
	if _, err := e.reverse(rev, "r3"); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.bal(t, u); a != 1000 {
		t.Fatalf("user has %d after reversing the reversal, want 1000", a)
	}
	e.checkJournal(t)
}

func TestReverseThatWouldOverdrawIsRefused(t *testing.T) {
	e := newEnv(t)
	b, u, v := e.broker(t), e.user(t, 1), e.user(t, 2)
	orig := e.fund(t, b, u, 1000, "f1")
	if _, err := e.post(transfer("t1", u, v, 400)); err != nil {
		t.Fatal(err)
	}
	before := e.count(t, "journal_entries")
	if _, err := e.reverse(orig, "r1"); !errors.Is(err, ledger.ErrInsufficient) {
		t.Fatalf("err = %v, want ErrInsufficient", err)
	}
	if e.count(t, "journal_entries") != before {
		t.Fatal("a refused reversal left a row in the journal")
	}
	// Because it was refused, the entry is still reversible later.
	if _, err := e.post(transfer("t2", v, u, 400)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.reverse(orig, "r2"); err != nil {
		t.Fatalf("reversal after repaying: %v", err)
	}
	e.checkJournal(t)
}

// Ten workers race to reverse the same entry: exactly one wins.
func TestConcurrentReversalsOfOneEntryOnlyOneWins(t *testing.T) {
	e := newEnv(t)
	b, u := e.broker(t), e.user(t, 1)
	orig := e.fund(t, b, u, 1000, "f1")
	var ok, already atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 10; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			_, err := e.reverse(orig, fmt.Sprintf("r%d", w))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ledger.ErrAlreadyReversed):
				already.Add(1)
			default:
				t.Error(err)
			}
		}(w)
	}
	wg.Wait()
	if ok.Load() != 1 || already.Load() != 9 {
		t.Fatalf("%d reversals won and %d were refused, want 1 and 9", ok.Load(), already.Load())
	}
	if a, _ := e.bal(t, u); a != 0 {
		t.Fatalf("user has %d, want 0 after exactly one reversal", a)
	}
	e.checkJournal(t)
}

func TestReverseOfUnknownEntry(t *testing.T) {
	e := newEnv(t)
	if _, err := e.reverse(999, "r1"); !errors.Is(err, ledger.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// Invariant 2, including the TRUNCATE hole: row triggers do not fire for it.
func TestJournalCannotBeChanged(t *testing.T) {
	e := newEnv(t)
	b, u := e.broker(t), e.user(t, 1)
	e.fund(t, b, u, 1000, "f1")
	for _, stmt := range []string{
		`UPDATE journal_lines SET amount = amount + 1`,
		`UPDATE journal_entries SET kind = 'x'`,
		`DELETE FROM journal_lines`,
		`DELETE FROM journal_entries`,
		`TRUNCATE journal_lines`,
		`TRUNCATE journal_entries CASCADE`,
		`TRUNCATE accounts CASCADE`,
	} {
		if _, err := e.pool.Exec(ctx, stmt); err == nil {
			t.Errorf("%q should be refused", stmt)
		}
	}
	if e.count(t, "journal_lines") != 2 || e.count(t, "journal_entries") != 1 {
		t.Fatal("the journal changed")
	}
}

// Two entries that touch the same two accounts in opposite order must not deadlock.
func TestOppositeLineOrderDoesNotDeadlock(t *testing.T) {
	e := newEnv(t)
	b, a1, a2 := e.broker(t), e.user(t, 1), e.user(t, 2)
	e.fund(t, b, a1, 1_000_000, "f1")
	e.fund(t, b, a2, 1_000_000, "f2")
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			from, to := a1, a2
			if w%2 == 1 {
				from, to = a2, a1
			}
			for i := 0; i < 50; i++ {
				if _, err := e.post(transfer(fmt.Sprintf("w%d-%d", w, i), from, to, 1)); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	e.checkJournal(t)
}

// Many workers moving money at random: nothing is created, lost or negative.
func TestConcurrentTransfersConserveMoney(t *testing.T) {
	e := newEnv(t)
	b := e.broker(t)
	const accounts, total = 6, 6000
	ids := make([]int64, accounts)
	for i := range ids {
		ids[i] = e.user(t, int64(i+1))
		e.fund(t, b, ids[i], total/accounts, fmt.Sprintf("fund%d", i))
	}
	var wg sync.WaitGroup
	for w := 0; w < 50; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(w), 7))
			for i := 0; i < 40; i++ {
				from, to := ids[r.IntN(accounts)], ids[r.IntN(accounts)]
				if from == to {
					continue
				}
				_, err := e.post(transfer(fmt.Sprintf("w%d-%d", w, i), from, to, int64(1+r.IntN(1500))))
				if err != nil && !errors.Is(err, ledger.ErrInsufficient) {
					t.Error(err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	var sum int64
	for _, id := range ids {
		a, r := e.bal(t, id)
		if a < 0 || r < 0 {
			t.Fatalf("account %d is negative: %d/%d", id, a, r)
		}
		sum += a + r
	}
	if sum != total {
		t.Fatalf("users hold %d, want %d", sum, total)
	}
	e.checkJournal(t)
}

// A random mix of transfers, reservations and reversals is checked against a
// plain in-memory model, step by step.
func TestLedgerMatchesModel(t *testing.T) {
	pool := testdb.Pool(t)
	q := db.New(pool)
	rapid.Check(t, func(rt *rapid.T) {
		if err := testdb.Reset(ctx, pool); err != nil {
			rt.Fatal(err)
		}
		e := &env{pool: pool, q: q}
		const n = 4
		ids := make([]int64, n)
		avail := make([]int64, n)
		res := make([]int64, n)
		b := e.broker(rt)
		pos := map[int64]int{}
		for i := range ids {
			ids[i] = e.user(rt, int64(i+1))
			pos[ids[i]] = i
			avail[i] = 1000
			e.fund(rt, b, ids[i], 1000, fmt.Sprintf("seed%d", i))
		}
		type posted struct {
			id       int64
			amounts  map[int]int64 // account index -> amount
			reversed bool
		}
		var entries []*posted

		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for step := 0; step < steps; step++ {
			key := fmt.Sprintf("k%d", step)
			switch rapid.IntRange(0, 2).Draw(rt, "op") {
			case 0: // reserve
				i := rapid.IntRange(0, n-1).Draw(rt, "acct")
				amt := rapid.Int64Range(1, 1500).Draw(rt, "amt")
				err := ledger.Reserve(ctx, q, ids[i], amt)
				if amt <= avail[i] {
					if err != nil {
						rt.Fatalf("reserve %d of %d refused: %v", amt, avail[i], err)
					}
					avail[i] -= amt
					res[i] += amt
				} else if !errors.Is(err, ledger.ErrInsufficient) {
					rt.Fatalf("reserve %d of %d: err = %v, want ErrInsufficient", amt, avail[i], err)
				}
			case 1: // transfer, maybe spending part of the sender's reservation
				from := rapid.IntRange(0, n-1).Draw(rt, "from")
				to := rapid.IntRange(0, n-1).Draw(rt, "to")
				if from == to {
					continue
				}
				amt := rapid.Int64Range(1, 1500).Draw(rt, "amt")
				used := rapid.Int64Range(0, res[from]).Draw(rt, "used")
				entry := transfer(key, ids[from], ids[to], amt)
				entry.Lines[0].Used = used
				id, err := e.post(entry)
				if avail[from]+used-amt >= 0 {
					if err != nil {
						rt.Fatalf("transfer refused: %v", err)
					}
					avail[from] += used - amt
					res[from] -= used
					avail[to] += amt
					entries = append(entries, &posted{id: id, amounts: map[int]int64{from: -amt, to: amt}})
				} else if !errors.Is(err, ledger.ErrInsufficient) {
					rt.Fatalf("overdraft: err = %v, want ErrInsufficient", err)
				}
			case 2: // reverse an earlier entry
				if len(entries) == 0 {
					continue
				}
				p := entries[rapid.IntRange(0, len(entries)-1).Draw(rt, "which")]
				id, err := e.reverse(p.id, key)
				if p.reversed {
					if !errors.Is(err, ledger.ErrAlreadyReversed) {
						rt.Fatalf("second reversal: err = %v", err)
					}
					continue
				}
				ok := true
				for i, a := range p.amounts {
					if avail[i]-a < 0 {
						ok = false
					}
				}
				if !ok {
					if !errors.Is(err, ledger.ErrInsufficient) {
						rt.Fatalf("overdrawing reversal: err = %v", err)
					}
					continue
				}
				if err != nil {
					rt.Fatalf("reversal refused: %v", err)
				}
				neg := map[int]int64{}
				for i, a := range p.amounts {
					avail[i] -= a
					neg[i] = -a
				}
				p.reversed = true
				entries = append(entries, &posted{id: id, amounts: neg})
			}
			for i := range ids {
				if a, r := e.bal(rt, ids[i]); a != avail[i] || r != res[i] {
					rt.Fatalf("account %d: database %d/%d, model %d/%d", i, a, r, avail[i], res[i])
				}
			}
		}
		e.checkJournal(rt)
	})
}

// The drift check must also notice a balance row that is missing or changed.
func TestDriftCheckSeesMissingAndChangedBalances(t *testing.T) {
	e := newEnv(t)
	b, u := e.broker(t), e.user(t, 1)
	e.fund(t, b, u, 1000, "f1")
	e.checkJournal(t)

	if _, err := e.pool.Exec(ctx, `UPDATE balances SET available = available + 1 WHERE account_id = $1`, u); err != nil {
		t.Fatal(err)
	}
	if bad, err := e.q.DriftedBalances(ctx); err != nil || len(bad) != 1 || bad[0] != u {
		t.Fatalf("changed balance: drifted = %v (%v), want [%d]", bad, err, u)
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM balances WHERE account_id = $1`, u); err != nil {
		t.Fatal(err)
	}
	if bad, err := e.q.DriftedBalances(ctx); err != nil || len(bad) != 1 || bad[0] != u {
		t.Fatalf("missing balance: drifted = %v (%v), want [%d]", bad, err, u)
	}
}

// M4 review gap: a line that moves nothing is not stored in the journal, so
// the database never checks its asset. Post must refuse it, otherwise a typo
// in the asset of a zero line would spend a reservation of the wrong asset.
func TestZeroAmountLineWithWrongAssetIsRefused(t *testing.T) {
	e := newEnv(t)
	b, u, v := e.broker(t), e.user(t, 1), e.user(t, 2)
	e.fund(t, b, u, 1000, "f1")
	entry := transfer("t1", u, v, 100)
	entry.Lines = append(entry.Lines, ledger.Line{AccountID: v, Asset: "COMI", Amount: 0})
	if _, err := e.post(entry); !errors.Is(err, ledger.ErrInvalid) {
		t.Fatalf("got %v, want ErrInvalid", err)
	}
	if a, _ := e.bal(t, u); a != 1000 {
		t.Fatalf("user has %d, want 1000", a)
	}
	if e.count(t, "journal_entries") != 1 {
		t.Fatal("a refused entry left a row in the journal")
	}
	e.checkJournal(t)
}
