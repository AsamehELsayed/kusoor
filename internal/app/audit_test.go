package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"kusoor/internal/broker"
	"kusoor/internal/engine"
)

// Tests for what the final audit (M11) found.

// One ticker that cannot be batched must not stop the tickers after it.
func TestOneFailingTickerDoesNotStopTheOthers(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	for i, tk := range []string{"COMI", "FWRY"} {
		u := int64(i + 1)
		deposit(t, a, f, u, 100_000, fmt.Sprint("d", u))
		if _, err := a.PlaceOrder(ctx, u, "o", engine.Buy, tk, 50_000); err != nil {
			t.Fatal(err)
		}
	}
	noPrice := errors.New("no price today")
	a.Prices = func(tk string) (int64, error) {
		if tk == "COMI" { // first in ticker order
			return 0, noPrice
		}
		return f.Price(tk)
	}

	ids, err := a.RunBatches(ctx)
	if !errors.Is(err, noPrice) {
		t.Fatalf("the failure must still be reported, got %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("batches %v, want the FWRY one", ids)
	}
	if s := orderStatus(t, a, 1).Status; s != "open" {
		t.Fatalf("COMI order should still be open, is %s", s)
	}
	if s := orderStatus(t, a, 2).Status; s != "batched" {
		t.Fatalf("FWRY order was blocked: %s", s)
	}
}

// The stored error text is cut to a length. Cutting in the middle of a letter
// made the database refuse the failure record, so the message was retried at
// once, forever, and blocked everything behind it.
func TestLongNonLatinBrokerErrorIsRecorded(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	s := newStub(f)
	s.set(func(broker.Order) (broker.Report, error, bool) {
		return broker.Report{}, errors.New(strings.Repeat("خ", 600)), true
	})
	a.Broker = s
	pendingBatches(t, a, f, "COMI")

	if _, err := a.Relay(context.Background(), 1); err != nil {
		t.Fatalf("recording the failure failed: %v", err)
	}
	r := outbox(t, a)[0]
	if r.Attempts != 1 || r.LastError == "" || r.Published {
		t.Fatalf("outbox row %+v", r)
	}
}

// Decision 27: a batch takes the oldest orders up to the cap and the rest wait
// for the next round, so a batch can always settle within the worker's time.
func TestBatchTakesAtMostTheCapAndTheRestWait(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	a.MaxBatchOrders = 2
	ctx := context.Background()
	if err := a.FundHouse(ctx, 1_000_000, "h"); err != nil {
		t.Fatal(err)
	}
	f.Deposit(1_000_000)
	deposit(t, a, f, 1, 500_000, "d")
	for i := range 5 {
		if _, err := a.PlaceOrder(ctx, 1, fmt.Sprint("o", i), engine.Buy, "COMI", 10_000); err != nil {
			t.Fatal(err)
		}
	}
	open := func() (ids []int64) {
		for id := int64(1); id <= 5; id++ {
			if orderStatus(t, a, id).Status == "open" {
				ids = append(ids, id)
			}
		}
		return ids
	}
	for _, want := range [][]int64{{3, 4, 5}, {5}, nil} {
		ids, err := a.RunBatches(ctx)
		if err != nil || len(ids) != 1 {
			t.Fatalf("batches %v, %v", ids, err)
		}
		if got := open(); !slices.Equal(got, want) {
			t.Fatalf("open orders %v, want %v", got, want)
		}
	}
	if _, err := a.Relay(ctx, 10); err != nil {
		t.Fatal(err)
	}
	for id := int64(1); id <= 5; id++ {
		if s := orderStatus(t, a, id).Status; s != "filled" && s != "partially_filled" {
			t.Fatalf("order %d is %s", id, s)
		}
	}
	checkInvariants(t, a)
}
