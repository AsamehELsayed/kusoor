package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
	"kusoor/internal/ledger"
)

// runOne places the orders, closes the batch and delivers the broker's answer.
func runOne(t *testing.T, a *App) int64 {
	t.Helper()
	ctx := context.Background()
	ids, err := a.RunBatches(ctx)
	if err != nil || len(ids) != 1 {
		t.Fatalf("RunBatches = %v, %v", ids, err)
	}
	if _, err := a.Relay(ctx, 10); err != nil {
		t.Fatal(err)
	}
	return ids[0]
}

func houseUnits(t *testing.T, a *App, ticker string) int64 {
	t.Helper()
	var u int64
	err := a.inTx(context.Background(), func(tx pgx.Tx, q *db.Queries) error {
		var err error
		u, err = a.houseUnits(context.Background(), q, ticker)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// The batch remembers the margin it was planned with.
func TestBatchStoresItsMargin(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	a.MarginBps = 100
	ctx := context.Background()
	deposit(t, a, f, 1, 1_000_000, "d1")
	if _, err := a.PlaceOrder(ctx, 1, "o1", engine.Buy, "COMI", 1_000_000); err != nil {
		t.Fatal(err)
	}
	id := runOne(t, a)
	var margin int64
	var status string
	if err := a.Pool.QueryRow(ctx, `SELECT margin_bps, status FROM batches WHERE id = $1`, id).Scan(&margin, &status); err != nil {
		t.Fatal(err)
	}
	if margin != 100 || status != "settled" {
		t.Fatalf("batch %d: margin %d status %s", id, margin, status)
	}
	checkInvariants(t, a)
}

// Settlement is decided by what the batch stored, not by today's setting.
func TestSettlementIgnoresALaterMarginChange(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	a.MarginBps = 100
	ctx := context.Background()
	deposit(t, a, f, 1, 1_000_000, "d1")
	if _, err := a.PlaceOrder(ctx, 1, "o1", engine.Buy, "COMI", 1_000_000); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunBatches(ctx); err != nil {
		t.Fatal(err)
	}
	a.MarginBps = 2000
	if _, err := a.Relay(ctx, 10); err != nil {
		t.Fatal(err)
	}
	o, _ := db.New(a.Pool).GetOrder(ctx, 1)
	if o.Status != "filled" && o.Status != "partially_filled" {
		t.Fatalf("order %+v", o)
	}
	checkInvariants(t, a)
}

// The broker fills 0.8% above the price we planned with. With a 1% margin the
// house is not left holding a whole share; without it, it is (decision ق١).
func TestMarginKeepsTheHouseFromHoldingSharesWhenPriceRises(t *testing.T) {
	left := map[int64]int64{}
	for _, margin := range []int64{0, 100} {
		// A subtest each: the test database is locked until the test ends.
		t.Run(fmt.Sprint("margin", margin), func(t *testing.T) {
			a, f := setup(t, broker.Faults{}, 1)
			a.MarginBps = margin
			ctx := context.Background()
			ref := int64(8015)
			a.Prices = func(string) (int64, error) { return ref, nil }
			f.SetPrice("COMI", ref*1008/1000)
			if err := a.FundHouse(ctx, 10_000_000, "h"); err != nil {
				t.Fatal(err)
			}
			f.Deposit(10_000_000)
			deposit(t, a, f, 1, 1_000_000, "d1") // 10,000 EGP
			if _, err := a.PlaceOrder(ctx, 1, "o1", engine.Buy, "COMI", 1_000_000); err != nil {
				t.Fatal(err)
			}
			runOne(t, a)
			left[margin] = houseUnits(t, a, "COMI")
			checkInvariants(t, a)
		})
	}
	if left[0] < engine.UnitsPerShare {
		t.Fatalf("without a margin the house should hold a whole share, holds %d units", left[0])
	}
	if left[100] >= engine.UnitsPerShare {
		t.Fatalf("with a margin the house holds %d units", left[100])
	}
}

// Invariants 2 and 4: one settlement entry per batch, and it cannot be posted
// a second time.
func TestSettlementIsOneJournalEntry(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	a.MarginBps = 100
	ctx := context.Background()
	for u := int64(1); u <= 3; u++ {
		deposit(t, a, f, u, 500_000, fmt.Sprint("d", u))
		if _, err := a.PlaceOrder(ctx, u, "o", engine.Buy, "COMI", 300_000); err != nil {
			t.Fatal(err)
		}
	}
	id := runOne(t, a)
	var n int
	if err := a.Pool.QueryRow(ctx, `SELECT count(*) FROM journal_entries WHERE batch_id = $1`, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("entries for the batch = %d (%v), want 1", n, err)
	}
	err := a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		b, err := q.GetBatchForUpdate(ctx, id)
		if err != nil {
			return err
		}
		return a.settle(ctx, tx, q, b, nil)
	})
	if !errors.Is(err, ledger.ErrDuplicate) {
		t.Fatalf("second settlement: got %v, want ErrDuplicate", err)
	}
	checkInvariants(t, a)
}

func TestDatabaseRefusesBadMargin(t *testing.T) {
	a, _ := setup(t, broker.Faults{}, 1)
	for _, m := range []int64{-1, 2001} {
		_, err := a.Pool.Exec(context.Background(),
			`INSERT INTO batches (ticker, ref_price, margin_bps) VALUES ('COMI', 8015, $1)`, m)
		if err == nil {
			t.Fatalf("margin %d was accepted", m)
		}
	}
}

// The app refuses to start a batch with a margin the engine would refuse.
func TestRunBatchRefusesBadMarginBeforeClaimingOrders(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 1, 100_000, "d1")
	if _, err := a.PlaceOrder(ctx, 1, "o1", engine.Buy, "COMI", 100_000); err != nil {
		t.Fatal(err)
	}
	a.MarginBps = 5000
	if _, err := a.RunBatches(ctx); !errors.Is(err, engine.ErrInvalidMargin) {
		t.Fatalf("got %v, want ErrInvalidMargin", err)
	}
	o, _ := db.New(a.Pool).GetOrder(ctx, 1)
	if o.Status != "open" {
		t.Fatalf("order was claimed: %+v", o)
	}
}
