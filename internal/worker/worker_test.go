package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"kusoor/internal/app"
	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
	"kusoor/internal/testdb"
)

func newWorker(t *testing.T) (*Worker, *app.App, *broker.Fake) {
	t.Helper()
	pool := testdb.Pool(t)
	fake := broker.NewFake(1, broker.Faults{}, map[string]int64{"COMI": 8015})
	a := &app.App{Pool: pool, Broker: fake, Prices: fake.Price, MarginBps: 100}
	ctx := context.Background()
	if err := a.FundHouse(ctx, 1_000_000, "h"); err != nil {
		t.Fatal(err)
	}
	_ = fake.DepositOnce("h", 1_000_000)
	if err := a.Deposit(ctx, 1, 50_000, "d1"); err != nil {
		t.Fatal(err)
	}
	_ = fake.DepositOnce("d1", 50_000)
	return &Worker{App: a, Interval: time.Second, TickTimeout: 5 * time.Second, Logf: func(string, ...any) {}}, a, fake
}

func TestTickBatchesSendsAndReconciles(t *testing.T) {
	w, a, _ := newWorker(t)
	ctx := context.Background()
	o, err := a.PlaceOrder(ctx, 1, "b", engine.Buy, "COMI", 50_000)
	if err != nil {
		t.Fatal(err)
	}
	res := w.Tick(ctx)
	if len(res.Errors) != 0 || len(res.Batches) != 1 {
		t.Fatalf("tick: %+v", res)
	}
	got, _ := db.New(a.Pool).GetOrder(ctx, o.ID)
	if got.Status != "filled" {
		t.Fatalf("order is %s, want filled", got.Status)
	}
	for _, r := range res.Reconcile.Rows {
		if r.Status != "match" {
			t.Fatalf("%s is %s", r.Asset, r.Status)
		}
	}
}

// A crash inside one step must not kill the worker loop.
func TestTickSurvivesAPanic(t *testing.T) {
	w, a, _ := newWorker(t)
	ctx := context.Background()
	if _, err := a.PlaceOrder(ctx, 1, "b", engine.Buy, "COMI", 1000); err != nil {
		t.Fatal(err)
	}
	a.Prices = func(string) (int64, error) { panic("boom") }
	res := w.Tick(ctx)
	if len(res.Errors) == 0 {
		t.Fatal("the panic should be reported as an error")
	}
	a.Prices = func(string) (int64, error) { return 8015, nil }
	if res := w.Tick(ctx); len(res.Errors) != 0 {
		t.Fatalf("the next tick should work: %v", res.Errors)
	}
}

func TestTickHonoursTheTimeout(t *testing.T) {
	w, a, _ := newWorker(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	res := w.Tick(ctx)
	if time.Since(start) > 2*time.Second || len(res.Errors) == 0 {
		t.Fatalf("a cancelled tick took %v with %d errors", time.Since(start), len(res.Errors))
	}
	_ = a
}

func TestRunStopsWhenTheContextEnds(t *testing.T) {
	w, _, _ := newWorker(t)
	w.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop")
	}
	_ = errors.New
}
