package app

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
	"kusoor/internal/ledger"
)

// These tests need a real Postgres with the migrations applied:
//
//	docker compose up -d --wait && goose up
//
// They are skipped when DATABASE_URL is not set.
func setup(t *testing.T, faults broker.Faults, seed uint64) (*App, *broker.Fake) {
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
	_, err = pool.Exec(ctx, `TRUNCATE reconciliations, outbox, executions, broker_orders, orders, batches,
		journal_lines, journal_entries, balances, accounts RESTART IDENTITY CASCADE`)
	if err != nil {
		t.Fatal(err)
	}
	fake := broker.NewFake(seed, faults, map[string]int64{"COMI": 8015, "FWRY": 1250})
	a := &App{Pool: pool, Broker: fake, Prices: fake.Price}
	return a, fake
}

func deposit(t *testing.T, a *App, f *broker.Fake, user, piastres int64, key string) {
	t.Helper()
	if err := a.Deposit(context.Background(), user, piastres, key); err != nil {
		t.Fatal(err)
	}
	f.Deposit(piastres)
}

// checkInvariants runs the database-wide checks that must hold after any step.
func checkInvariants(t *testing.T, a *App) {
	t.Helper()
	ctx := context.Background()
	q := db.New(a.Pool)
	if bad, err := q.UnbalancedAssets(ctx); err != nil || len(bad) > 0 {
		t.Fatalf("invariant 1 broken: unbalanced assets %v (%v)", bad, err)
	}
	if bad, err := q.DriftedBalances(ctx); err != nil || len(bad) > 0 {
		t.Fatalf("balances drifted from the journal for accounts %v (%v)", bad, err)
	}
	recs, err := a.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Status != "match" {
			t.Fatalf("invariant 5 broken: %s ours %d broker %d", r.Asset, r.OurTotal, r.BrokerTotal)
		}
	}
}

// 1000 orders race for a balance that covers exactly 600 of them.
func TestConcurrentReservations(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 1, 600*1000, "d1")

	var ok, short atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := a.PlaceOrder(ctx, 1, fmt.Sprintf("c%d", i), engine.Buy, "COMI", 1000)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ledger.ErrInsufficient):
				short.Add(1)
			default:
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 600 || short.Load() != 400 {
		t.Fatalf("got %d accepted and %d refused, want 600 and 400", ok.Load(), short.Load())
	}
	checkInvariants(t, a)
}

func TestPlaceOrderIsIdempotent(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 7, 50_000, "d7")
	o1, err := a.PlaceOrder(ctx, 7, "same-key", engine.Buy, "COMI", 20_000)
	if err != nil {
		t.Fatal(err)
	}
	o2, err := a.PlaceOrder(ctx, 7, "same-key", engine.Buy, "COMI", 20_000)
	if err != nil {
		t.Fatal(err)
	}
	if o1.ID != o2.ID {
		t.Fatalf("retry created a second order")
	}
	q := db.New(a.Pool)
	acct, _ := ledger.Account(ctx, q, ledger.OwnerUser, ptr(int64(7)), ledger.Cash)
	b, _ := q.GetBalance(ctx, acct)
	if b.Reserved != 20_000 || b.Available != 30_000 {
		t.Fatalf("reserved %d available %d, want 20000 and 30000", b.Reserved, b.Available)
	}
}

func TestJournalIsAppendOnlyAndBalanced(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	deposit(t, a, f, 1, 1000, "d1")
	if _, err := a.Pool.Exec(ctx, `UPDATE journal_lines SET amount = amount + 1`); err == nil {
		t.Fatal("updating the journal should fail")
	}
	if _, err := a.Pool.Exec(ctx, `DELETE FROM journal_entries`); err == nil {
		t.Fatal("deleting from the journal should fail")
	}
	// An unbalanced entry written straight to the database is refused at commit.
	_, err := a.Pool.Exec(ctx, `WITH e AS (INSERT INTO journal_entries (kind, idempotency_key) VALUES ('bad', 'bad') RETURNING id)
		INSERT INTO journal_lines (entry_id, account_id, asset, amount) SELECT id, 1, 'EGP', 5 FROM e`)
	if err == nil {
		t.Fatal("an unbalanced entry should be refused")
	}
}

// The worked example: buyers and a seller net out, the broker buys whole shares.
func TestBatchEndToEnd(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	if err := a.FundHouse(ctx, 1_000_000, "h"); err != nil {
		t.Fatal(err)
	}
	f.Deposit(1_000_000)
	deposit(t, a, f, 1, 50_000, "mona")
	deposit(t, a, f, 2, 50_000, "karim")
	for u, amt := range map[int64]int64{1: 20_000, 2: 50_000} {
		if _, err := a.PlaceOrder(ctx, u, "b", engine.Buy, "COMI", amt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.RunBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Relay(ctx, 10); err != nil {
		t.Fatal(err)
	}
	q := db.New(a.Pool)
	for _, id := range []int64{1, 2} {
		o, _ := q.GetOrder(ctx, id)
		if o.Status != "filled" || *o.FilledUnits <= 0 || *o.Cash > *o.Amount {
			t.Fatalf("order %d: %+v", id, o)
		}
	}
	checkInvariants(t, a)
}

// Two workers batch at the same time; every order lands in exactly one batch.
func TestTwoWorkersNeverShareAnOrder(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	for u := int64(1); u <= 50; u++ {
		deposit(t, a, f, u, 10_000, fmt.Sprint(u))
		if _, err := a.PlaceOrder(ctx, u, "x", engine.Buy, "COMI", 10_000); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := a.RunBatches(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var unbatched, doubled int
	_ = a.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE batch_id IS NULL) FROM orders`).Scan(&unbatched)
	_ = a.Pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT batch_id FROM orders GROUP BY id, batch_id HAVING count(*) > 1) x`).Scan(&doubled)
	if unbatched != 0 || doubled != 0 {
		t.Fatalf("unbatched %d doubled %d", unbatched, doubled)
	}
}

// Chaos: random users, random orders, a broker that rejects, part-fills,
// times out and repeats itself. After every round all invariants must hold.
func TestChaos(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3} {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) {
			faults := broker.Faults{Reject: 0.1, Partial: 0.3, Timeout: 0.2, Duplicate: 0.3, MultiFill: 0.3}
			a, f := setup(t, faults, seed)
			ctx := context.Background()
			rng := rand.New(rand.NewPCG(seed, 99))
			if err := a.FundHouse(ctx, 50_000_000, "h"); err != nil {
				t.Fatal(err)
			}
			f.Deposit(50_000_000)
			const users = 30
			for u := int64(1); u <= users; u++ {
				deposit(t, a, f, u, rng.Int64N(2_000_000)+10_000, fmt.Sprint(u))
			}
			q := db.New(a.Pool)
			tickers := []string{"COMI", "FWRY"}
			for round := 0; round < 8; round++ {
				for i := 0; i < 40; i++ {
					u := rng.Int64N(users) + 1
					tk := tickers[rng.IntN(2)]
					key := fmt.Sprintf("r%d-%d", round, i)
					if rng.IntN(3) == 0 {
						acct, _ := ledger.Account(ctx, q, ledger.OwnerUser, &u, tk)
						b, _ := q.GetBalance(ctx, acct)
						if b.Available > 0 {
							_, err := a.PlaceOrder(ctx, u, key, engine.Sell, tk, rng.Int64N(b.Available)+1)
							if err != nil && !errors.Is(err, ledger.ErrInsufficient) {
								t.Fatal(err)
							}
						}
						continue
					}
					_, err := a.PlaceOrder(ctx, u, key, engine.Buy, tk, rng.Int64N(100_000)+100)
					if err != nil && !errors.Is(err, ledger.ErrInsufficient) {
						t.Fatal(err)
					}
				}
				if rng.IntN(2) == 0 {
					f.SetPrice(tickers[rng.IntN(2)], 1000+rng.Int64N(9000))
				}
				if _, err := a.RunBatches(ctx); err != nil {
					t.Fatal(err)
				}
				for k := 0; k < 20; k++ { // keep relaying until timeouts are retried away
					if _, err := a.Relay(ctx, 50); err != nil {
						t.Fatal(err)
					}
				}
				checkInvariants(t, a)
			}
			var open, pending int
			_ = a.Pool.QueryRow(ctx, `SELECT count(*) FROM orders WHERE status IN ('open','batched')`).Scan(&open)
			_ = a.Pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE published_at IS NULL`).Scan(&pending)
			if open != 0 || pending != 0 {
				t.Fatalf("%d orders not finished, %d messages not sent", open, pending)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }
