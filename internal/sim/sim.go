package sim

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"kusoor/internal/app"
	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
	"kusoor/internal/ledger"
	"kusoor/internal/testdb"
	"kusoor/internal/worker"
)

// Prices are the starting market, piastres per share.
var Prices = map[string]int64{"COMI": 8015, "FWRY": 1250, "TMGH": 6230}

var tickers = []string{"COMI", "FWRY", "TMGH"}

// Scenario is one way of running the system.
type Scenario struct {
	Name           string        `json:"name"`
	Faults         broker.Faults `json:"faults"`
	Users          int           `json:"users"`
	Rounds         int           `json:"rounds"`
	OrdersPerRound int           `json:"orders_per_round"`
	SellShare      float64       `json:"sell_share"`
	// Drift moves the market up to ±2% before every broker call, more than
	// the 1% safety margin, so buyers' money sometimes does not stretch.
	Drift bool `json:"drift"`
	// The broker is down (every call ErrUnavailable) for rounds in [OutageFrom, OutageTo).
	OutageFrom int `json:"outage_from"`
	OutageTo   int `json:"outage_to"`
	// CrashEvery: every n-th broker call, the worker dies right after the
	// broker executed and before anything was saved.
	CrashEvery int `json:"crash_every"`
	// Storm: each order is sent by this many goroutines at the same moment.
	Storm int `json:"storm"`
	// Workers ticking at the same time.
	Workers int `json:"workers"`
}

// Concurrent scenarios cannot repeat exactly: the order of goroutines changes.
func (s Scenario) Concurrent() bool { return s.Storm > 1 || s.Workers > 1 }

var allFaults = broker.Faults{Reject: 0.05, Partial: 0.2, Timeout: 0.1, Duplicate: 0.2, MultiFill: 0.2, Down: 0.05, Hang: 0.03}

// Scenarios are the named scenarios, in the order they are reported.
func Scenarios() []Scenario {
	return []Scenario{
		{Name: "calm", Users: 40, Rounds: 15, OrdersPerRound: 25, SellShare: 0.3},
		{Name: "faulty", Faults: allFaults, Users: 40, Rounds: 15, OrdersPerRound: 25, SellShare: 0.3, Drift: true},
		{Name: "outage", Faults: broker.Faults{Partial: 0.1}, Users: 40, Rounds: 15, OrdersPerRound: 25, SellShare: 0.3, OutageFrom: 4, OutageTo: 9},
		{Name: "crash", Faults: broker.Faults{Partial: 0.1, Duplicate: 0.1}, Users: 40, Rounds: 15, OrdersPerRound: 25, SellShare: 0.3, CrashEvery: 3},
		{Name: "retry-storm", Faults: broker.Faults{Timeout: 0.1, Duplicate: 0.2}, Users: 20, Rounds: 10, OrdersPerRound: 20, SellShare: 0.3, Storm: 8, Workers: 2},
		{Name: "mixed", Faults: broker.Faults{Partial: 0.1, Timeout: 0.05, Duplicate: 0.1, MultiFill: 0.1}, Users: 60, Rounds: 20, OrdersPerRound: 30, SellShare: 0.45, Drift: true},
	}
}

func Find(name string) (Scenario, bool) {
	for _, s := range Scenarios() {
		if s.Name == name {
			return s, true
		}
	}
	return Scenario{}, false
}

// RoundViolation is a violation and the round it was found in (-1: final).
type RoundViolation struct {
	Round int `json:"round"`
	Violation
}

type Timing struct {
	PlaceP50Ms   float64 `json:"place_p50_ms"`
	PlaceP95Ms   float64 `json:"place_p95_ms"`
	TickP50Ms    float64 `json:"tick_p50_ms"`
	TickP95Ms    float64 `json:"tick_p95_ms"`
	TotalMs      float64 `json:"total_ms"`
	OrdersPerSec float64 `json:"orders_per_sec"`
}

type Result struct {
	Scenario         string         `json:"scenario"`
	Seed             uint64         `json:"seed"`
	Placed           int            `json:"placed"`
	Retries          int            `json:"idempotent_retries"`
	Conflicts        int            `json:"conflicting_retries"`
	Refused          map[string]int `json:"refused"`
	Orders           map[string]int `json:"orders_by_status"`
	Batches          int            `json:"batches"`
	BrokerOrders     map[string]int `json:"broker_orders_by_status"`
	Executions       int            `json:"executions"`
	DuplicateReports int            `json:"duplicate_exec_reports"`
	BrokerCalls      map[string]int `json:"broker_calls"`
	TickErrors       map[string]int `json:"tick_errors"`
	DrainRounds      int            `json:"drain_rounds"`
	// What filled buyers paid as a share of what they reserved, in basis
	// points: the 1% margin (D3) means about 9900 when the price holds.
	BuyerPaidMinBps int64            `json:"buyer_paid_min_bps"`
	BuysBelowMargin int              `json:"buys_below_margin"`
	Checks          map[string]int   `json:"checks_run"`
	Violations      []RoundViolation `json:"violations"`
	Fingerprint     string           `json:"fingerprint"`
	Timing          Timing           `json:"timing"`
}

func (r Result) OK() bool { return len(r.Violations) == 0 }

// simBroker wraps the fake broker: it counts every call, moves the market,
// and kills the worker after an execution when the scenario asks for it.
type simBroker struct {
	inner *broker.Fake

	mu         sync.Mutex
	rng        *rand.Rand
	drift      bool
	crashEvery int
	cancel     context.CancelFunc // the running round's context
	calls      int
	outcomes   map[string]int
}

func (b *simBroker) Submit(ctx context.Context, o broker.Order) (broker.Report, error) {
	b.mu.Lock()
	b.calls++
	crash := b.crashEvery > 0 && b.calls%b.crashEvery == 0
	cancel := b.cancel
	if b.drift {
		if p, err := b.inner.Price(o.Ticker); err == nil {
			np := p + p*(b.rng.Int64N(401)-200)/10_000
			b.inner.SetPrice(o.Ticker, max(np, 1))
		}
	}
	b.mu.Unlock()

	rep, err := b.inner.Submit(ctx, o)
	outcome := "ok"
	switch {
	case err == nil && rep.Rejected:
		outcome = "rejected"
	case errors.Is(err, broker.ErrTimeout):
		outcome = "timeout_after_execute"
	case errors.Is(err, broker.ErrUnavailable):
		outcome = "unavailable"
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "hang_cut_off"
	case errors.Is(err, broker.ErrPermanent):
		outcome = "permanent"
	case err != nil:
		outcome = "other_error"
	}
	if crash && err == nil && cancel != nil {
		outcome = "crash_after_execute"
		cancel()
		err, rep = context.Canceled, broker.Report{}
	}
	b.mu.Lock()
	b.outcomes[outcome]++
	b.mu.Unlock()
	return rep, err
}

func (b *simBroker) Positions(ctx context.Context) (map[string]int64, error) {
	return b.inner.Positions(ctx)
}

type placed struct {
	user   int64
	key    string
	side   engine.Side
	ticker string
	n      int64
	id     int64
}

type runner struct {
	sc     Scenario
	pool   *pgxpool.Pool
	app    *app.App
	fake   *broker.Fake
	sb     *simBroker
	chk    *Checker
	rng    *rand.Rand
	res    *Result
	done   []placed
	place  []time.Duration
	ticks  []time.Duration
	mu     sync.Mutex
	worker []*worker.Worker
}

// Run empties the database, runs the scenario with one seed and checks the
// invariants after every round and at the end. The caller must own the
// database (tests take testdb.Pool, cmd/sim takes the same lock).
func Run(ctx context.Context, pool *pgxpool.Pool, sc Scenario, seed uint64) (Result, error) {
	r, err := run(ctx, pool, sc, seed)
	if r == nil {
		return Result{}, err
	}
	return *r.res, err
}

func run(ctx context.Context, pool *pgxpool.Pool, sc Scenario, seed uint64) (*runner, error) {
	start := time.Now()
	if err := testdb.Reset(ctx, pool); err != nil {
		return nil, err
	}
	fake := broker.NewFake(seed, sc.Faults, clonePrices())
	sb := &simBroker{inner: fake, rng: rand.New(rand.NewPCG(seed, 2)), drift: sc.Drift, crashEvery: sc.CrashEvery, outcomes: map[string]int{}}
	a := &app.App{Pool: pool, Broker: sb, Prices: fake.Price, MarginBps: 100,
		BrokerTimeout: 50 * time.Millisecond, Backoff: func(int) time.Duration { return 0 }}
	r := &runner{sc: sc, pool: pool, app: a, fake: fake, sb: sb, chk: &Checker{Broker: fake},
		rng: rand.New(rand.NewPCG(seed, 1)),
		res: &Result{Scenario: sc.Name, Seed: seed, Refused: map[string]int{}, TickErrors: map[string]int{}}}
	for i := 0; i < max(sc.Workers, 1); i++ {
		r.worker = append(r.worker, &worker.Worker{App: a, TickTimeout: time.Minute, Logf: func(string, ...any) {}})
	}

	if err := r.fund(ctx); err != nil {
		return r, err
	}
	for round := 0; round < sc.Rounds; round++ {
		if round == sc.OutageFrom && sc.OutageTo > sc.OutageFrom {
			fake.SetFaults(broker.Faults{Down: 1})
		}
		if round == sc.OutageTo && sc.OutageTo > sc.OutageFrom {
			fake.SetFaults(sc.Faults)
		}
		if err := r.orders(ctx, round); err != nil {
			return r, err
		}
		r.tick(ctx, round)
		if err := r.check(ctx, round, false); err != nil {
			return r, err
		}
	}

	// Drain: the broker heals and everything waiting goes through.
	fake.SetFaults(broker.Faults{})
	sb.mu.Lock()
	sb.drift, sb.crashEvery = false, 0
	sb.mu.Unlock()
	// Stop when everything is through, or when three rounds in a row made no
	// progress: a broken system then fails in seconds instead of looping.
	best, stalled := -1, 0
	for r.res.DrainRounds < 30 && stalled < 3 {
		r.res.DrainRounds++
		r.tick(ctx, -2)
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM orders WHERE status IN ('open','batched'))
			+ (SELECT count(*) FROM outbox WHERE published_at IS NULL)`).Scan(&waiting); err != nil {
			return r, err
		}
		if waiting == 0 {
			break
		}
		if best < 0 || waiting < best {
			best, stalled = waiting, 0
		} else {
			stalled++
		}
	}
	if err := r.check(ctx, -1, true); err != nil {
		return r, err
	}
	if err := r.summarise(ctx); err != nil {
		return r, err
	}
	r.res.Timing.TotalMs = ms(time.Since(start))
	return r, nil
}

func clonePrices() map[string]int64 {
	m := make(map[string]int64, len(Prices))
	for k, v := range Prices {
		m[k] = v
	}
	return m
}

// fund gives the house working cash and every user a deposit, broker first
// (as the API does), then sends every deposit a second time as a retry.
func (r *runner) fund(ctx context.Context) error {
	const house = 1_000_000_00
	if err := r.fake.DepositOnce("house", house); err != nil {
		return err
	}
	if err := r.app.FundHouse(ctx, house, "house"); err != nil {
		return err
	}
	r.chk.Deposited += house
	for u := int64(1); u <= int64(r.sc.Users); u++ {
		amt := 1_000_00 + r.rng.Int64N(50_000_00)
		for range 2 { // the second time is a retry and must change nothing
			if err := r.fake.DepositOnce(fmt.Sprintf("u%d:init", u), amt); err != nil {
				return err
			}
			if err := r.app.Deposit(ctx, u, amt, "init"); err != nil {
				return err
			}
		}
		r.chk.Deposited += amt
	}
	return nil
}

func (r *runner) violate(round int, check, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.res.Violations = append(r.res.Violations, RoundViolation{round, Violation{check, detail}})
}

// orders sends one round of orders: valid buys and sells, bad input, retries
// of earlier orders, and retries with changed data.
func (r *runner) orders(ctx context.Context, round int) error {
	q := db.New(r.pool)
	for i := 0; i < r.sc.OrdersPerRound; i++ {
		user := 1 + r.rng.Int64N(int64(r.sc.Users))
		ticker := tickers[r.rng.IntN(len(tickers))]
		key := fmt.Sprintf("r%d-%d", round, i)
		roll := r.rng.Float64()

		switch {
		case roll < 0.03: // bad input: refused, nothing written
			n, t, want := int64(0), ticker, app.ErrBadOrder
			if r.rng.IntN(2) == 0 {
				n, t, want = 100_00, "NOPE1", app.ErrUnknownTicker
			}
			_, err := r.app.PlaceOrder(ctx, user, key, engine.Buy, t, n)
			if !errors.Is(err, want) {
				r.violate(round, "Contract", fmt.Sprintf("bad order %s: want %v, got %v", key, want, err))
			}
			r.res.Refused["bad_input"]++
			continue
		case roll < 0.08 && len(r.done) > 0: // retry an earlier order, same data
			p := r.done[r.rng.IntN(len(r.done))]
			o, err := r.app.PlaceOrder(ctx, p.user, p.key, p.side, p.ticker, p.n)
			if err != nil || o.ID != p.id {
				r.violate(round, "NoDoubleExec", fmt.Sprintf("retry of %d/%s: got order %d, err %v; want order %d", p.user, p.key, o.ID, err, p.id))
			}
			r.res.Retries++
			continue
		case roll < 0.10 && len(r.done) > 0: // same key, different data
			p := r.done[r.rng.IntN(len(r.done))]
			_, err := r.app.PlaceOrder(ctx, p.user, p.key, p.side, p.ticker, p.n+1)
			if !errors.Is(err, app.ErrIdempotencyMismatch) {
				r.violate(round, "Contract", fmt.Sprintf("conflicting retry of %d/%s: want mismatch, got %v", p.user, p.key, err))
			}
			r.res.Conflicts++
			continue
		}

		side, n := engine.Buy, 10_00+r.rng.Int64N(5_000_00)
		if r.rng.Float64() < r.sc.SellShare {
			bals, err := q.UserBalances(ctx, &user)
			if err != nil {
				return err
			}
			for _, b := range bals {
				if b.Asset == ticker && b.Available > 0 {
					side, n = engine.Sell, 1+r.rng.Int64N(b.Available)
				}
			}
		}
		r.place1(ctx, round, placed{user: user, key: key, side: side, ticker: ticker, n: n})
	}
	return nil
}

// place1 sends one order, Storm times at once when the scenario asks.
func (r *runner) place1(ctx context.Context, round int, p placed) {
	copies := max(r.sc.Storm, 1)
	type answer struct {
		id  int64
		err error
		d   time.Duration
	}
	answers := make([]answer, copies)
	var wg sync.WaitGroup
	for c := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.Now()
			o, err := r.app.PlaceOrder(ctx, p.user, p.key, p.side, p.ticker, p.n)
			answers[c] = answer{o.ID, err, time.Since(t)}
		}()
	}
	wg.Wait()

	first := answers[0]
	for _, a := range answers {
		r.place = append(r.place, a.d)
		if (a.err == nil) != (first.err == nil) || a.id != first.id {
			r.violate(round, "NoDoubleExec", fmt.Sprintf("order %d/%s sent %d times at once: answers differ (%d, %v) vs (%d, %v)",
				p.user, p.key, copies, first.id, first.err, a.id, a.err))
		}
	}
	switch {
	case first.err == nil:
		p.id = first.id
		r.done = append(r.done, p)
		r.res.Placed++
	case errors.Is(first.err, ledger.ErrInsufficient):
		r.res.Refused["insufficient"]++
	default:
		r.violate(round, "Contract", fmt.Sprintf("order %d/%s: unexpected error %v", p.user, p.key, first.err))
	}
}

// tick runs one round of every worker at the same time.
// A worker error is a violation, except the cut-off work of a simulated crash.
func (r *runner) tick(ctx context.Context, round int) {
	t := time.Now()
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.sb.mu.Lock()
	r.sb.cancel = cancel
	r.sb.mu.Unlock()

	var wg sync.WaitGroup
	results := make([]worker.TickResult, len(r.worker))
	for i, w := range r.worker {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = w.Tick(tctx)
		}()
	}
	wg.Wait()
	r.ticks = append(r.ticks, time.Since(t))
	for _, res := range results {
		for _, err := range res.Errors {
			msg := err.Error()
			if len(msg) > 90 {
				msg = msg[:90]
			}
			r.res.TickErrors[msg]++
			if !(r.sc.CrashEvery > 0 && errors.Is(err, context.Canceled)) {
				r.violate(round, "WorkerError", err.Error())
			}
		}
	}
}

func (r *runner) check(ctx context.Context, round int, final bool) error {
	var vs []Violation
	var err error
	if final {
		vs, err = r.chk.Final(ctx, r.pool)
	} else {
		vs, err = r.chk.Round(ctx, r.pool)
	}
	if err != nil {
		return fmt.Errorf("round %d check: %w", round, err)
	}
	for _, v := range vs {
		r.violate(round, v.Check, v.Detail)
	}
	return nil
}

func (r *runner) summarise(ctx context.Context) error {
	res := r.res
	res.Checks = r.chk.Runs
	res.BrokerCalls = r.sb.outcomes
	var err error
	if res.Orders, err = countBy(ctx, r.pool, `SELECT status, count(*) FROM orders GROUP BY status`); err != nil {
		return err
	}
	if res.BrokerOrders, err = countBy(ctx, r.pool, `SELECT status, count(*) FROM broker_orders GROUP BY status`); err != nil {
		return err
	}
	if err := r.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM batches), (SELECT count(*) FROM executions)`).
		Scan(&res.Batches, &res.Executions); err != nil {
		return err
	}
	var overpaid int
	if err := r.pool.QueryRow(ctx, `SELECT COALESCE(min(cash * 10000 / amount), 10000),
		count(*) FILTER (WHERE (cash + 1) * 10100 < amount * 10000), count(*) FILTER (WHERE cash > amount)
		FROM orders WHERE side = 'buy' AND status IN ('filled', 'partially_filled')`).
		Scan(&res.BuyerPaidMinBps, &res.BuysBelowMargin, &overpaid); err != nil {
		return err
	}
	if overpaid > 0 {
		r.violate(-1, "BuyerPaysAtMostReserved", fmt.Sprintf("%d buy orders paid more than they reserved", overpaid))
	}
	// D3: with a full fill and a steady price, a buyer spends at least
	// amount/1.01 (the 1% margin), less at most one piastre of rounding to
	// whole piastres. Partial fills and price moves beyond the margin may cost
	// more.
	if r.sc.Faults.Partial == 0 && !r.sc.Drift && res.BuysBelowMargin > 0 {
		r.violate(-1, "MarginBound", fmt.Sprintf("%d buy orders spent less than amount/1.01 minus one piastre (lowest %d bps)", res.BuysBelowMargin, res.BuyerPaidMinBps))
	}
	for _, rep := range r.fake.Reports() {
		seen := map[string]bool{}
		for _, e := range rep.Execs {
			if seen[e.ID] {
				res.DuplicateReports++
			}
			seen[e.ID] = true
		}
	}
	if res.Fingerprint, err = Fingerprint(ctx, r.pool, r.fake); err != nil {
		return err
	}
	res.Timing.PlaceP50Ms, res.Timing.PlaceP95Ms = pct(r.place, 50), pct(r.place, 95)
	res.Timing.TickP50Ms, res.Timing.TickP95Ms = pct(r.ticks, 50), pct(r.ticks, 95)
	return nil
}

func countBy(ctx context.Context, pool *pgxpool.Pool, sql string) (map[string]int, error) {
	rows, err := pool.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// Fingerprint is one hash of the end state: every order's outcome, every
// journal line, and the broker's positions. The same seed must give the same
// fingerprint.
func Fingerprint(ctx context.Context, pool *pgxpool.Pool, fake *broker.Fake) (string, error) {
	pos, err := fake.Positions(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, k := range sortedKeys(pos) {
		fmt.Fprintf(&b, "%s=%d;", k, pos[k])
	}
	var h string
	err = pool.QueryRow(ctx, `SELECT md5(
		COALESCE((SELECT string_agg(id || ':' || status || ':' || COALESCE(filled_units, -1) || ':' || COALESCE(cash, -1), ',' ORDER BY id) FROM orders), '')
		|| '|' || COALESCE((SELECT string_agg(id || ':' || entry_id || ':' || account_id || ':' || amount, ',' ORDER BY id) FROM journal_lines), '')
		|| '|' || $1)`, b.String()).Scan(&h)
	return h, err
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func pct(ds []time.Duration, p int) float64 {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	i := (len(s)*p + 99) / 100
	return ms(s[max(i-1, 0)])
}
