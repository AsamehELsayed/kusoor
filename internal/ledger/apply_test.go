package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"kusoor/internal/ledger"
)

// counter counts the statements sent on one connection.
type counter struct{ n atomic.Int64 }

func (c *counter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (c *counter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// statementsFor posts the entry on a fresh connection and returns how many
// statements Post sent (BEGIN and COMMIT not counted).
func statementsFor(t *testing.T, entry ledger.Entry) int64 {
	t.Helper()
	cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	c := &counter{}
	cfg.Tracer = c
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	before := c.n.Load()
	if _, err := ledger.Post(ctx, tx, entry); err != nil {
		t.Fatal(err)
	}
	n := c.n.Load() - before
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return n
}

// spread is an entry that moves one piastre from the broker to each of n
// users. Each user also gets a line that moves nothing, like the lines
// settlement writes for an unfilled order: their accounts are checked too.
func (e *env) spread(t *testing.T, key string, first int64, n int) ledger.Entry {
	t.Helper()
	b := e.broker(t)
	lines := []ledger.Line{{AccountID: b, Asset: ledger.Cash, Amount: -int64(n)}}
	for i := range n {
		u := e.user(t, first+int64(i))
		lines = append(lines,
			ledger.Line{AccountID: u, Asset: ledger.Cash, Amount: 1},
			ledger.Line{AccountID: u, Asset: ledger.Cash})
	}
	return ledger.Entry{Kind: "spread", Key: key, Lines: lines}
}

// The number of statements one entry sends must not grow with its lines.
// Before M9.2 every line sent its own balance update.
func TestPostUsesAFixedNumberOfStatements(t *testing.T) {
	e := newEnv(t)
	small := statementsFor(t, e.spread(t, "s10", 1, 10))
	big := statementsFor(t, e.spread(t, "s200", 1000, 200))
	t.Logf("10 lines: %d statements, 200 lines: %d statements", small, big)
	if small != big {
		t.Fatalf("10 lines sent %d statements but 200 lines sent %d", small, big)
	}
	e.checkJournal(t)
}

// An account that appears on two lines gets both: their amounts and the
// reservation they use add up.
func TestAccountTwiceInOneEntryIsSummed(t *testing.T) {
	e := newEnv(t)
	b, u, h := e.broker(t), e.user(t, 1), e.user(t, 2)
	e.fund(t, b, u, 1000, "f1")
	if err := ledger.Reserve(ctx, e.q, u, 400); err != nil {
		t.Fatal(err)
	}
	_, err := e.post(ledger.Entry{Kind: "t", Key: "t1", Lines: []ledger.Line{
		{AccountID: u, Asset: ledger.Cash, Amount: -100, Used: 200},
		{AccountID: h, Asset: ledger.Cash, Amount: 250},
		{AccountID: u, Asset: ledger.Cash, Amount: -150, Used: 200},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if a, r := e.bal(t, u); a != 750 || r != 0 {
		t.Fatalf("user has %d/%d, want 750/0", a, r)
	}
	if a, _ := e.bal(t, h); a != 250 {
		t.Fatalf("receiver has %d, want 250", a)
	}
	e.checkJournal(t)
}

// Decision 22: only where each account ends up is checked. The user has 50 and
// the entry takes 100 then gives 60 back, so the user ends with 10. Before M9.2
// the first line alone was checked and the entry was refused.
func TestOnlyTheFinalBalanceOfAnAccountIsChecked(t *testing.T) {
	e := newEnv(t)
	b, u, v := e.broker(t), e.user(t, 1), e.user(t, 2)
	e.fund(t, b, u, 50, "f1")
	_, err := e.post(ledger.Entry{Kind: "t", Key: "t1", Lines: []ledger.Line{
		{AccountID: u, Asset: ledger.Cash, Amount: -100},
		{AccountID: v, Asset: ledger.Cash, Amount: 100},
		{AccountID: u, Asset: ledger.Cash, Amount: 60},
		{AccountID: b, Asset: ledger.Cash, Amount: -60},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := e.bal(t, u); a != 10 {
		t.Fatalf("user has %d, want 10", a)
	}
	e.checkJournal(t)
}

// Using more than the reservation names the account and leaves nothing behind.
func TestShortReservationNamesTheAccount(t *testing.T) {
	e := newEnv(t)
	b, u, v := e.broker(t), e.user(t, 1), e.user(t, 2)
	e.fund(t, b, u, 1000, "f1")
	if err := ledger.Reserve(ctx, e.q, u, 300); err != nil {
		t.Fatal(err)
	}
	entry := transfer("t1", u, v, 100)
	entry.Lines[0].Used = 301
	_, err := e.post(entry)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("account %d", u)) {
		t.Fatalf("err = %v, want one that names account %d", err, u)
	}
	if errors.Is(err, ledger.ErrInsufficient) {
		t.Fatal("a short reservation is a bug in the caller, not a lack of money")
	}
	if a, r := e.bal(t, u); a != 700 || r != 300 {
		t.Fatalf("user has %d/%d, want 700/300", a, r)
	}
	e.checkJournal(t)
}

// Two accounts without enough money: ErrInsufficient names the lower one.
func TestOverdraftNamesTheFirstShortAccount(t *testing.T) {
	e := newEnv(t)
	b, u, v, w := e.broker(t), e.user(t, 1), e.user(t, 2), e.user(t, 3)
	e.fund(t, b, u, 10, "f1")
	e.fund(t, b, v, 10, "f2")
	_, err := e.post(ledger.Entry{Kind: "t", Key: "t1", Lines: []ledger.Line{
		{AccountID: v, Asset: ledger.Cash, Amount: -20},
		{AccountID: u, Asset: ledger.Cash, Amount: -20},
		{AccountID: w, Asset: ledger.Cash, Amount: 40},
	}})
	if !errors.Is(err, ledger.ErrInsufficient) || !strings.Contains(err.Error(), fmt.Sprintf("account %d", u)) {
		t.Fatalf("err = %v, want ErrInsufficient for account %d", err, u)
	}
	if a, _ := e.bal(t, w); a != 0 {
		t.Fatalf("receiver got %d from a refused entry", a)
	}
	e.checkJournal(t)
}

// Every asset sums to zero line by line, but one account's own lines add up
// past int64. That is refused before the database sees it.
func TestPerAccountSumOverflowIsRefused(t *testing.T) {
	e := newEnv(t)
	b, u := e.broker(t), e.user(t, 1)
	_, err := e.post(ledger.Entry{Kind: "t", Key: "t1", Lines: []ledger.Line{
		{AccountID: u, Asset: ledger.Cash, Amount: math.MaxInt64},
		{AccountID: b, Asset: ledger.Cash, Amount: -math.MaxInt64},
		{AccountID: u, Asset: ledger.Cash, Amount: math.MaxInt64},
		{AccountID: b, Asset: ledger.Cash, Amount: -math.MaxInt64},
	}})
	if !errors.Is(err, ledger.ErrOverflow) {
		t.Fatalf("err = %v, want ErrOverflow", err)
	}
	e.checkJournal(t)
}
