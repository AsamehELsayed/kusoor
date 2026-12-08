package sim

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"kusoor/internal/app"
	"kusoor/internal/broker"
	"kusoor/internal/engine"
	"kusoor/internal/ledger"
	"kusoor/internal/testdb"
)

// LoadResult is one load test: many buy orders placed by concurrent clients,
// then one batch round, each step timed, then every invariant checked.
type LoadResult struct {
	Orders       int            `json:"orders"`
	Clients      int            `json:"clients"`
	Users        int            `json:"users"`
	Placed       int            `json:"placed"`
	Refused      int            `json:"refused"`
	OrdersPerSec float64        `json:"orders_per_sec"` // every attempt, refused ones included
	PlacedPerSec float64        `json:"placed_per_sec"` // accepted orders only
	PlaceP50Ms   float64        `json:"place_p50_ms"`
	PlaceP95Ms   float64        `json:"place_p95_ms"`
	PlaceMaxMs   float64        `json:"place_max_ms"`
	BatchMs      float64        `json:"batch_ms"`
	RelayMs      float64        `json:"relay_ms"`
	ReconcileMs  float64        `json:"reconcile_ms"`
	CheckMs      float64        `json:"check_ms"`
	Batches      int            `json:"batches"`
	Executions   int            `json:"executions"`
	JournalLines int            `json:"journal_lines"`
	Checks       map[string]int `json:"checks_run"`
	Violations   []Violation    `json:"violations"`
}

// Load buys only: a sale needs shares that a first round would have to buy.
func Load(ctx context.Context, pool *pgxpool.Pool, orders, clients int, seed uint64) (LoadResult, error) {
	res := LoadResult{Orders: orders, Clients: clients, Users: 200}
	if err := testdb.Reset(ctx, pool); err != nil {
		return res, err
	}
	fake := broker.NewFake(seed, broker.Faults{}, clonePrices())
	a := &app.App{Pool: pool, Broker: fake, Prices: fake.Price, MarginBps: 100}
	chk := &Checker{Broker: fake}
	const house = 1_000_000_00
	if err := fake.DepositOnce("house", house); err != nil {
		return res, err
	}
	if err := a.FundHouse(ctx, house, "house"); err != nil {
		return res, err
	}
	chk.Deposited += house
	const each = 100_000_00
	for u := int64(1); u <= int64(res.Users); u++ {
		if err := fake.DepositOnce(fmt.Sprintf("u%d", u), each); err != nil {
			return res, err
		}
		if err := a.Deposit(ctx, u, each, "init"); err != nil {
			return res, err
		}
		chk.Deposited += each
	}

	type job struct {
		user   int64
		key    string
		ticker string
		amount int64
	}
	rng := rand.New(rand.NewPCG(seed, 9))
	jobs := make(chan job, orders)
	for i := range orders {
		jobs <- job{1 + rng.Int64N(int64(res.Users)), fmt.Sprintf("load-%d", i), tickers[rng.IntN(len(tickers))], 10_00 + rng.Int64N(500_00)}
	}
	close(jobs)

	var mu sync.Mutex
	var durs []time.Duration
	var firstErr error
	var wg sync.WaitGroup
	start := time.Now()
	for range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				t := time.Now()
				_, err := a.PlaceOrder(ctx, j.user, j.key, engine.Buy, j.ticker, j.amount)
				d := time.Since(t)
				mu.Lock()
				durs = append(durs, d)
				switch {
				case err == nil:
					res.Placed++
				case errors.Is(err, ledger.ErrInsufficient):
					res.Refused++
				case firstErr == nil:
					firstErr = err
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return res, firstErr
	}
	elapsed := time.Since(start).Seconds()
	res.OrdersPerSec = float64(orders) / elapsed
	res.PlacedPerSec = float64(res.Placed) / elapsed
	res.PlaceP50Ms, res.PlaceP95Ms, res.PlaceMaxMs = pct(durs, 50), pct(durs, 95), pct(durs, 100)

	// A batch takes a limited number of orders, so a big load needs more than
	// one round.
	for {
		t := time.Now()
		ids, err := a.RunBatches(ctx)
		if err != nil {
			return res, err
		}
		res.BatchMs += ms(time.Since(t))
		if len(ids) == 0 {
			break
		}
		t = time.Now()
		if _, err := a.Relay(ctx, 1000); err != nil {
			return res, err
		}
		res.RelayMs += ms(time.Since(t))
	}
	t := time.Now()
	if _, err := a.Reconcile(ctx); err != nil {
		return res, err
	}
	res.ReconcileMs = ms(time.Since(t))

	t = time.Now()
	vs, err := chk.Final(ctx, pool)
	if err != nil {
		return res, err
	}
	res.CheckMs = ms(time.Since(t))
	res.Violations, res.Checks = vs, chk.Runs
	err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM batches), (SELECT count(*) FROM executions), (SELECT count(*) FROM journal_lines)`).
		Scan(&res.Batches, &res.Executions, &res.JournalLines)
	return res, err
}
