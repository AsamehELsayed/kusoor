package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"pgregory.net/rapid"

	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
	"kusoor/internal/ledger"
	"kusoor/internal/testdb"
)

type tb interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func userBalance(t tb, a *App, user int64, asset string) (avail, reserved int64) {
	t.Helper()
	q := db.New(a.Pool)
	acct, err := ledger.Account(context.Background(), q, ledger.OwnerUser, &user, asset)
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.GetBalance(context.Background(), acct)
	if err != nil {
		t.Fatal(err)
	}
	return b.Available, b.Reserved
}

func countRows(t tb, a *App, table string) int {
	t.Helper()
	var n int
	if err := a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// grantShares gives a user units of a ticker, the other side being the broker.
func grantShares(t tb, a *App, f *broker.Fake, user int64, ticker string, units int64, key string) {
	t.Helper()
	ctx := context.Background()
	f.Hold(ticker, units)
	err := a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		u, err := ledger.Account(ctx, q, ledger.OwnerUser, &user, ticker)
		if err != nil {
			return err
		}
		b, err := ledger.Account(ctx, q, ledger.OwnerBroker, nil, ticker)
		if err != nil {
			return err
		}
		_, err = ledger.Post(ctx, tx, ledger.Entry{Kind: "test_grant", Key: key, Lines: []ledger.Line{
			{AccountID: u, Asset: ticker, Amount: units}, {AccountID: b, Asset: ticker, Amount: -units}}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRetryWithDifferentDataIsRefused(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 1, 100_000, "d1")
	grantShares(t, a, f, 1, "COMI", 5_000_000, "g1")
	if _, err := a.PlaceOrder(ctx, 1, "k", engine.Buy, "COMI", 20_000); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		side   engine.Side
		ticker string
		n      int64
	}{
		{"other amount", engine.Buy, "COMI", 20_001},
		{"other ticker", engine.Buy, "FWRY", 20_000},
		{"other side", engine.Sell, "COMI", 20_000},
	}
	for _, c := range cases {
		if _, err := a.PlaceOrder(ctx, 1, "k", c.side, c.ticker, c.n); !errors.Is(err, ErrIdempotencyMismatch) {
			t.Errorf("%s: err = %v, want ErrIdempotencyMismatch", c.name, err)
		}
	}
	if av, res := userBalance(t, a, 1, ledger.Cash); av != 80_000 || res != 20_000 {
		t.Fatalf("cash %d/%d, want 80000/20000", av, res)
	}
	if n := countRows(t, a, "orders"); n != 1 {
		t.Fatalf("%d orders, want 1", n)
	}
	checkInvariants(t, a)
}

func TestTwentyRacingRetriesMakeOneOrder(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 1, 100_000, "d1")
	ids := make(chan int64, 20)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := a.PlaceOrder(ctx, 1, "same", engine.Buy, "COMI", 30_000)
			if err != nil {
				t.Error(err)
				return
			}
			ids <- o.ID
		}()
	}
	wg.Wait()
	close(ids)
	var first int64
	for id := range ids {
		if first == 0 {
			first = id
		}
		if id != first {
			t.Fatalf("retries returned different orders: %d and %d", first, id)
		}
	}
	if av, res := userBalance(t, a, 1, ledger.Cash); av != 70_000 || res != 30_000 {
		t.Fatalf("cash %d/%d, want 70000/30000", av, res)
	}
	if n := countRows(t, a, "orders"); n != 1 {
		t.Fatalf("%d orders, want 1", n)
	}
	checkInvariants(t, a)
}

func TestFailedOrderLeavesNothingAndCanBeRetried(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 1, 10_000, "d1")
	if _, err := a.PlaceOrder(ctx, 1, "k", engine.Buy, "COMI", 50_000); !errors.Is(err, ledger.ErrInsufficient) {
		t.Fatalf("err = %v, want ErrInsufficient", err)
	}
	if n := countRows(t, a, "orders"); n != 0 {
		t.Fatalf("the refused order was kept: %d rows", n)
	}
	deposit(t, a, f, 1, 90_000, "d2")
	o, err := a.PlaceOrder(ctx, 1, "k", engine.Buy, "COMI", 50_000)
	if err != nil {
		t.Fatalf("retry after funding: %v", err)
	}
	if av, res := userBalance(t, a, 1, ledger.Cash); av != 50_000 || res != 50_000 || o.Status != "open" {
		t.Fatalf("cash %d/%d status %s", av, res, o.Status)
	}
	checkInvariants(t, a)
}

func TestBadOrdersAreRefusedBeforeAnythingIsWritten(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 1, 100_000, "d1")
	long := strings.Repeat("x", 101)
	cases := []struct {
		name   string
		user   int64
		key    string
		side   engine.Side
		ticker string
		n      int64
		want   error
	}{
		{"user zero", 0, "k", engine.Buy, "COMI", 100, ErrBadOrder},
		{"user negative", -3, "k", engine.Buy, "COMI", 100, ErrBadOrder},
		{"empty key", 1, "", engine.Buy, "COMI", 100, ErrBadOrder},
		{"long key", 1, long, engine.Buy, "COMI", 100, ErrBadOrder},
		{"bad side", 1, "k", engine.Side("hold"), "COMI", 100, ErrBadOrder},
		{"lower case ticker", 1, "k", engine.Buy, "comi", 100, ErrBadOrder},
		{"cash as ticker", 1, "k", engine.Buy, "EGP", 100, ErrBadOrder},
		{"long ticker", 1, "k", engine.Buy, "ABCDEFGHIJKLM", 100, ErrBadOrder},
		{"ticker without a price", 1, "k", engine.Buy, "ZZZZ", 100, ErrUnknownTicker},
		{"zero amount", 1, "k", engine.Buy, "COMI", 0, ErrBadOrder},
		{"negative amount", 1, "k", engine.Buy, "COMI", -5, ErrBadOrder},
	}
	for _, c := range cases {
		if _, err := a.PlaceOrder(ctx, c.user, c.key, c.side, c.ticker, c.n); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if n := countRows(t, a, "orders"); n != 0 {
		t.Fatalf("%d orders were written by refused requests", n)
	}
	if av, res := userBalance(t, a, 1, ledger.Cash); av != 100_000 || res != 0 {
		t.Fatalf("cash %d/%d changed", av, res)
	}
	checkInvariants(t, a)
}

func TestSellOrderReservesUnits(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 1, 100_000, "d1")
	grantShares(t, a, f, 1, "COMI", 3_000_000, "g1")
	if _, err := a.PlaceOrder(ctx, 1, "s1", engine.Sell, "COMI", 2_000_000); err != nil {
		t.Fatal(err)
	}
	if av, res := userBalance(t, a, 1, "COMI"); av != 1_000_000 || res != 2_000_000 {
		t.Fatalf("units %d/%d, want 1000000/2000000", av, res)
	}
	if _, err := a.PlaceOrder(ctx, 1, "s2", engine.Sell, "COMI", 1_000_001); !errors.Is(err, ledger.ErrInsufficient) {
		t.Fatalf("selling more than owned: err = %v", err)
	}
	if av, res := userBalance(t, a, 1, ledger.Cash); av != 100_000 || res != 0 {
		t.Fatalf("a sell order touched cash: %d/%d", av, res)
	}
	checkInvariants(t, a)
}

func TestDepositKeysBelongToTheUser(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	for _, u := range []int64{1, 2} {
		if err := a.Deposit(ctx, u, 5_000, "same-key"); err != nil {
			t.Fatal(err)
		}
		f.Deposit(5_000)
	}
	for _, u := range []int64{1, 2} {
		if av, _ := userBalance(t, a, u, ledger.Cash); av != 5_000 {
			t.Fatalf("user %d has %d, want 5000: the other user's key swallowed the deposit", u, av)
		}
	}
	// A retry by the same user is applied once.
	if err := a.Deposit(ctx, 1, 5_000, "same-key"); err != nil {
		t.Fatal(err)
	}
	if av, _ := userBalance(t, a, 1, ledger.Cash); av != 5_000 {
		t.Fatalf("retry changed the balance to %d", av)
	}
	// The same key with another amount is a client mistake, not a retry.
	if err := a.Deposit(ctx, 1, 9_000, "same-key"); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("err = %v, want ErrIdempotencyMismatch", err)
	}
	for _, bad := range []struct {
		user, amt int64
		key       string
	}{{0, 100, "k"}, {1, 0, "k"}, {1, -5, "k"}, {1, 100, ""}} {
		if err := a.Deposit(ctx, bad.user, bad.amt, bad.key); !errors.Is(err, ErrBadOrder) {
			t.Errorf("Deposit(%v): err = %v, want ErrBadOrder", bad, err)
		}
	}
	checkInvariants(t, a)
}

func TestFundHouseRetryWithDifferentAmountIsRefused(t *testing.T) {
	a, _ := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	if err := a.FundHouse(ctx, 1_000, "h"); err != nil {
		t.Fatal(err)
	}
	if err := a.FundHouse(ctx, 1_000, "h"); err != nil {
		t.Fatalf("same retry: %v", err)
	}
	if err := a.FundHouse(ctx, 2_000, "h"); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("err = %v, want ErrIdempotencyMismatch", err)
	}
	if err := a.FundHouse(ctx, 0, "h2"); !errors.Is(err, ErrBadOrder) {
		t.Fatalf("zero funding: err = %v", err)
	}
}

// Random orders, with repeated keys, against a plain in-memory model.
func TestPlaceOrderMatchesModel(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		if err := testdb.Reset(ctx, a.Pool); err != nil {
			rt.Fatal(err)
		}
		const users = 3
		type order struct {
			side   engine.Side
			ticker string
			n      int64
			id     int64
		}
		cash := make([]int64, users+1) // available
		cashRes := make([]int64, users+1)
		units := make([]int64, users+1)
		unitsRes := make([]int64, users+1)
		for u := int64(1); u <= users; u++ {
			if err := a.Deposit(ctx, u, 10_000, fmt.Sprintf("d%d", u)); err != nil {
				rt.Fatal(err)
			}
			cash[u] = 10_000
			grantShares(rt, a, f, u, "COMI", 3_000_000, fmt.Sprintf("g%d", u))
			units[u] = 3_000_000
		}
		seen := map[string]order{}
		kept := 0
		steps := rapid.IntRange(1, 30).Draw(rt, "steps")
		for i := 0; i < steps; i++ {
			u := int64(rapid.IntRange(1, users).Draw(rt, "user"))
			key := fmt.Sprintf("k%d", rapid.IntRange(0, 4).Draw(rt, "key"))
			side := engine.Buy
			var n int64
			if rapid.Bool().Draw(rt, "sell") {
				side = engine.Sell
				n = rapid.Int64Range(1, 2_000_000).Draw(rt, "qty")
			} else {
				n = rapid.Int64Range(1, 6_000).Draw(rt, "amount")
			}
			o, err := a.PlaceOrder(ctx, u, key, side, "COMI", n)
			id := fmt.Sprintf("%d/%s", u, key)
			prev, again := seen[id]
			switch {
			case again && (prev.side != side || prev.n != n):
				if !errors.Is(err, ErrIdempotencyMismatch) {
					rt.Fatalf("different data under a used key: err = %v", err)
				}
			case again:
				if err != nil || o.ID != prev.id {
					rt.Fatalf("retry: order %d err %v, want order %d", o.ID, err, prev.id)
				}
			default:
				free := cash[u]
				if side == engine.Sell {
					free = units[u]
				}
				if n > free {
					if !errors.Is(err, ledger.ErrInsufficient) {
						rt.Fatalf("not enough (%d of %d): err = %v", n, free, err)
					}
					continue
				}
				if err != nil {
					rt.Fatalf("order refused: %v", err)
				}
				if side == engine.Buy {
					cash[u] -= n
					cashRes[u] += n
				} else {
					units[u] -= n
					unitsRes[u] += n
				}
				seen[id] = order{side: side, ticker: "COMI", n: n, id: o.ID}
				kept++
			}
		}
		for u := int64(1); u <= users; u++ {
			if av, res := userBalance(rt, a, u, ledger.Cash); av != cash[u] || res != cashRes[u] {
				rt.Fatalf("user %d cash %d/%d, model %d/%d", u, av, res, cash[u], cashRes[u])
			}
			if av, res := userBalance(rt, a, u, "COMI"); av != units[u] || res != unitsRes[u] {
				rt.Fatalf("user %d units %d/%d, model %d/%d", u, av, res, units[u], unitsRes[u])
			}
		}
		if n := countRows(rt, a, "orders"); n != kept {
			rt.Fatalf("%d orders in the database, model %d", n, kept)
		}
		q := db.New(a.Pool)
		if bad, err := q.UnbalancedAssets(ctx); err != nil || len(bad) > 0 {
			rt.Fatalf("unbalanced: %v %v", bad, err)
		}
		if bad, err := q.DriftedBalances(ctx); err != nil || len(bad) > 0 {
			rt.Fatalf("drift: %v %v", bad, err)
		}
	})
}

// The same rules are enforced by the database, not only by PlaceOrder.
func TestDatabaseRefusesBadOrderRows(t *testing.T) {
	a, _ := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	for name, stmt := range map[string]string{
		"user zero":     `INSERT INTO orders (user_id, client_order_id, side, ticker, amount) VALUES (0, 'k', 'buy', 'COMI', 5)`,
		"empty key":     `INSERT INTO orders (user_id, client_order_id, side, ticker, amount) VALUES (1, '', 'buy', 'COMI', 5)`,
		"long key":      `INSERT INTO orders (user_id, client_order_id, side, ticker, amount) VALUES (1, repeat('x', 101), 'buy', 'COMI', 5)`,
		"lower ticker":  `INSERT INTO orders (user_id, client_order_id, side, ticker, amount) VALUES (1, 'k', 'buy', 'comi', 5)`,
		"cash ticker":   `INSERT INTO orders (user_id, client_order_id, side, ticker, amount) VALUES (1, 'k', 'buy', 'EGP', 5)`,
		"no amount":     `INSERT INTO orders (user_id, client_order_id, side, ticker, qty) VALUES (1, 'k', 'buy', 'COMI', 5)`,
		"negative qty":  `INSERT INTO orders (user_id, client_order_id, side, ticker, qty) VALUES (1, 'k', 'sell', 'COMI', -5)`,
		"unknown state": `INSERT INTO orders (user_id, client_order_id, side, ticker, amount, status) VALUES (1, 'k', 'buy', 'COMI', 5, 'weird')`,
	} {
		if _, err := a.Pool.Exec(ctx, stmt); err == nil {
			t.Errorf("%s: the database accepted the row", name)
		}
	}
	if _, err := a.Pool.Exec(ctx, `INSERT INTO orders (user_id, client_order_id, side, ticker, amount) VALUES (1, 'ok', 'buy', 'COMI', 5)`); err != nil {
		t.Fatalf("a valid row was refused: %v", err)
	}
}
