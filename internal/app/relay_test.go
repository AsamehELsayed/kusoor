package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
)

// stub is a broker whose answers a test decides. Unless fn says otherwise it
// passes the call to the fake broker.
type stub struct {
	inner *broker.Fake
	mu    sync.Mutex
	calls map[string]int
	fn    func(o broker.Order) (broker.Report, error, bool)
}

func newStub(inner *broker.Fake) *stub { return &stub{inner: inner, calls: map[string]int{}} }

func (s *stub) Submit(ctx context.Context, o broker.Order) (broker.Report, error) {
	s.mu.Lock()
	s.calls[o.Ticker]++
	fn := s.fn
	s.mu.Unlock()
	if fn != nil {
		if rep, err, handled := fn(o); handled {
			return rep, err
		}
	}
	return s.inner.Submit(ctx, o)
}

func (s *stub) Positions(ctx context.Context) (map[string]int64, error) {
	return s.inner.Positions(ctx)
}

func (s *stub) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		n += c
	}
	return n
}

func (s *stub) set(fn func(o broker.Order) (broker.Report, error, bool)) {
	s.mu.Lock()
	s.fn = fn
	s.mu.Unlock()
}

// pendingBatches funds the house, then gives each ticker one buyer and one
// closed batch whose broker message is waiting in the outbox.
func pendingBatches(t *testing.T, a *App, f *broker.Fake, tickers ...string) {
	t.Helper()
	ctx := context.Background()
	if err := a.FundHouse(ctx, 1_000_000, "h"); err != nil {
		t.Fatal(err)
	}
	f.Deposit(1_000_000)
	for i, tk := range tickers {
		u := int64(i + 1)
		deposit(t, a, f, u, 500_000, fmt.Sprint("d", u))
		if _, err := a.PlaceOrder(ctx, u, "o", engine.Buy, tk, 500_000); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.RunBatches(ctx); err != nil {
		t.Fatal(err)
	}
}

type outboxRow struct {
	ID          int64
	Attempts    int
	Future      bool
	LastError   string
	NeedsLook   bool
	Published   bool
	BrokerTopic string
}

func outbox(t *testing.T, a *App) []outboxRow {
	t.Helper()
	rows, err := a.Pool.Query(context.Background(), `SELECT id, attempts, next_attempt_at > now(), COALESCE(last_error, ''), needs_attention, published_at IS NOT NULL, topic FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.ID, &r.Attempts, &r.Future, &r.LastError, &r.NeedsLook, &r.Published, &r.BrokerTopic); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func orderStatus(t *testing.T, a *App, id int64) db.Order {
	t.Helper()
	o, err := db.New(a.Pool).GetOrder(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestBackoffGrowsAndHasACap(t *testing.T) {
	if DefaultBackoff(1) != time.Second || DefaultBackoff(2) != 2*time.Second || DefaultBackoff(3) != 4*time.Second {
		t.Fatalf("backoff starts %v %v %v", DefaultBackoff(1), DefaultBackoff(2), DefaultBackoff(3))
	}
	prev := time.Duration(0)
	for n := 0; n < 200; n++ {
		d := DefaultBackoff(n)
		if d < prev || d < time.Second || d > 5*time.Minute {
			t.Fatalf("attempt %d: %v (previous %v)", n, d, prev)
		}
		prev = d
	}
	if DefaultBackoff(1<<30) != 5*time.Minute {
		t.Fatal("no cap for a huge attempt count")
	}
}

// A message that just failed must not be sent again before its time.
func TestFailedMessageWaitsForItsTime(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	s := newStub(f)
	s.set(func(broker.Order) (broker.Report, error, bool) { return broker.Report{}, broker.ErrTimeout, true })
	a.Broker, a.Backoff = s, func(int) time.Duration { return time.Hour }
	pendingBatches(t, a, f, "COMI")
	ctx := context.Background()
	if n, err := a.Relay(ctx, 10); err != nil || n != 1 {
		t.Fatalf("first relay: %d, %v", n, err)
	}
	if n, err := a.Relay(ctx, 10); err != nil || n != 0 {
		t.Fatalf("second relay should find nothing due: %d, %v", n, err)
	}
	if s.total() != 1 {
		t.Fatalf("broker was called %d times, want 1", s.total())
	}
	r := outbox(t, a)[0]
	if r.Attempts != 1 || !r.Future || r.Published || !strings.Contains(r.LastError, "timeout") {
		t.Fatalf("outbox row %+v", r)
	}
}

// One message that keeps failing must not stop the messages behind it.
func TestStuckMessageDoesNotBlockOtherTickers(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	s := newStub(f)
	s.set(func(o broker.Order) (broker.Report, error, bool) {
		if o.Ticker == "COMI" {
			return broker.Report{}, broker.ErrUnavailable, true
		}
		return broker.Report{}, nil, false
	})
	a.Broker, a.Backoff = s, func(int) time.Duration { return time.Hour }
	pendingBatches(t, a, f, "COMI", "FWRY")
	if _, err := a.Relay(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if o := orderStatus(t, a, 1); o.Status != "batched" {
		t.Fatalf("COMI order should still wait, is %s", o.Status)
	}
	if o := orderStatus(t, a, 2); o.Status != "filled" && o.Status != "partially_filled" {
		t.Fatalf("FWRY order was blocked: %s", o.Status)
	}
	checkInvariants(t, a)
}

// Invariant 5 with a refusal: the broker says no for good, the customer gets
// the reservation back, and nothing is left hanging.
func TestPermanentErrorSettlesTheBatchAsRejected(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	s := newStub(f)
	s.set(func(broker.Order) (broker.Report, error, bool) {
		return broker.Report{}, fmt.Errorf("%w: market closed", broker.ErrPermanent), true
	})
	a.Broker = s
	pendingBatches(t, a, f, "COMI")
	if _, err := a.Relay(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	o := orderStatus(t, a, 1)
	if o.Status != "unfilled" || *o.Cash != 0 {
		t.Fatalf("order %+v", o)
	}
	if r := outbox(t, a)[0]; !r.Published {
		t.Fatalf("message should be done: %+v", r)
	}
	var st string
	_ = a.Pool.QueryRow(context.Background(), `SELECT status FROM broker_orders`).Scan(&st)
	if st != "rejected" {
		t.Fatalf("broker order is %s", st)
	}
	var avail, reserved int64
	_ = a.Pool.QueryRow(context.Background(), `SELECT b.available, b.reserved FROM balances b JOIN accounts x ON x.id = b.account_id WHERE x.owner_type = 'user' AND x.user_id = 1 AND x.asset = 'EGP'`).Scan(&avail, &reserved)
	if avail != 500_000 || reserved != 0 {
		t.Fatalf("user has %d available and %d reserved, want 500000 and 0", avail, reserved)
	}
	checkInvariants(t, a)
}

// After ten failures the message is flagged for a person, and it stays
// sendable: a timeout may mean the broker did execute.
func TestMessageIsFlaggedAfterTenFailuresButNotDropped(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	s := newStub(f)
	s.set(func(broker.Order) (broker.Report, error, bool) { return broker.Report{}, broker.ErrTimeout, true })
	a.Broker = s
	pendingBatches(t, a, f, "COMI")
	ctx := context.Background()
	for i := 0; i < 9; i++ {
		if _, err := a.Relay(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	if stuck, err := a.Stuck(ctx); err != nil || len(stuck) != 0 {
		t.Fatalf("flagged too early: %v, %v", stuck, err)
	}
	if _, err := a.Relay(ctx, 1); err != nil {
		t.Fatal(err)
	}
	stuck, err := a.Stuck(ctx)
	if err != nil || len(stuck) != 1 || stuck[0].Attempts != 10 {
		t.Fatalf("after ten failures: %v, %v", stuck, err)
	}
	s.set(nil) // the broker recovers
	if n, err := a.Relay(ctx, 5); err != nil || n != 1 {
		t.Fatalf("recovered relay: %d, %v", n, err)
	}
	if o := orderStatus(t, a, 1); o.Status != "filled" && o.Status != "partially_filled" {
		t.Fatalf("order after recovery: %s", o.Status)
	}
	if stuck, _ := a.Stuck(ctx); len(stuck) != 0 {
		t.Fatalf("still flagged after it was sent: %v", stuck)
	}
	checkInvariants(t, a)
}

// A broker that hangs is cut off by the timeout; it must not keep the row
// (and a database connection) for ever.
func TestHangingBrokerIsCutOffByTheTimeout(t *testing.T) {
	a, f := setup(t, broker.Faults{Hang: 1}, 1)
	a.BrokerTimeout, a.Backoff = 100*time.Millisecond, func(int) time.Duration { return time.Hour }
	pendingBatches(t, a, f, "COMI")
	start := time.Now()
	if n, err := a.Relay(context.Background(), 5); err != nil || n != 1 {
		t.Fatalf("relay: %d, %v", n, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("relay took %v", time.Since(start))
	}
	r := outbox(t, a)[0]
	if r.Attempts != 1 || r.Published || !strings.Contains(r.LastError, "deadline") {
		t.Fatalf("outbox row %+v", r)
	}
}

// A report that cannot be settled (more shares than we ordered) is a broker
// bug. It must back off and be visible, not stop the relay.
func TestSettlementFailureBacksOffInsteadOfStopping(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	s := newStub(f)
	s.set(func(o broker.Order) (broker.Report, error, bool) {
		if o.Ticker != "COMI" {
			return broker.Report{}, nil, false
		}
		units := (o.Shares + 1) * 1_000_000
		return broker.Report{Execs: []broker.Exec{{ID: "OVER", Units: units, Cost: (o.Shares + 1) * 8015}}}, nil, true
	})
	a.Broker, a.Backoff = s, func(int) time.Duration { return time.Hour }
	pendingBatches(t, a, f, "COMI", "FWRY")
	if _, err := a.Relay(context.Background(), 10); err != nil {
		t.Fatalf("relay stopped: %v", err)
	}
	rows := outbox(t, a)
	if rows[0].Attempts != 1 || rows[0].Published || !strings.Contains(rows[0].LastError, "more than ordered") {
		t.Fatalf("COMI row %+v", rows[0])
	}
	if !rows[1].Published {
		t.Fatalf("FWRY row was blocked: %+v", rows[1])
	}
	var n int
	_ = a.Pool.QueryRow(context.Background(), `SELECT count(*) FROM executions WHERE broker_exec_id = 'OVER'`).Scan(&n)
	if n != 0 {
		t.Fatal("the failed settlement left an execution behind")
	}
	if o := orderStatus(t, a, 1); o.Status != "batched" {
		t.Fatalf("COMI order is %s", o.Status)
	}
}

// A repeated execution id with the same data is a harmless duplicate report.
// The same id with different data is a broker bug: refuse it.
func TestReusedExecutionIDWithDifferentDataIsRefused(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	s := newStub(f)
	size := int64(0)
	s.set(func(o broker.Order) (broker.Report, error, bool) {
		size++
		units := o.Shares * 1_000_000
		if size > 1 {
			units -= 1_000_000 // same id, different units
		}
		return broker.Report{Execs: []broker.Exec{{ID: "DUP", Units: units, Cost: o.Shares * 8015}}}, nil, true
	})
	a.Broker, a.Backoff = s, func(int) time.Duration { return time.Hour }
	ctx := context.Background()
	pendingBatches(t, a, f, "COMI")
	if _, err := a.Relay(ctx, 5); err != nil {
		t.Fatal(err)
	}
	deposit(t, a, f, 9, 500_000, "d9")
	if _, err := a.PlaceOrder(ctx, 9, "o", engine.Buy, "COMI", 500_000); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Relay(ctx, 5); err != nil {
		t.Fatal(err)
	}
	rows := outbox(t, a)
	last := rows[len(rows)-1]
	if last.Published || last.Attempts != 1 || !strings.Contains(last.LastError, "execution") {
		t.Fatalf("second message %+v", last)
	}
}

// Inside one report, the same id with other units is refused, while the same
// id with the same data (the broker's duplicate report) is fine.
func TestSameIDTwiceInOneReportMustAgree(t *testing.T) {
	for name, tc := range map[string]struct {
		second int64
		ok     bool
	}{"same data": {0, true}, "other units": {1_000_000, false}} {
		t.Run(name, func(t *testing.T) {
			a, f := setup(t, broker.Faults{}, 1)
			s := newStub(f)
			s.set(func(o broker.Order) (broker.Report, error, bool) {
				u, c := o.Shares*1_000_000, o.Shares*8015
				return broker.Report{Execs: []broker.Exec{{ID: "TWICE", Units: u, Cost: c}, {ID: "TWICE", Units: u - tc.second, Cost: c}}}, nil, true
			})
			a.Broker, a.Backoff = s, func(int) time.Duration { return time.Hour }
			pendingBatches(t, a, f, "COMI")
			if _, err := a.Relay(context.Background(), 5); err != nil {
				t.Fatal(err)
			}
			if r := outbox(t, a)[0]; r.Published != tc.ok {
				t.Fatalf("published=%v, want %v (%+v)", r.Published, tc.ok, r)
			}
		})
	}
}

func TestDatabaseRefusesNegativeAttempts(t *testing.T) {
	a, _ := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	if _, err := a.Pool.Exec(ctx, `INSERT INTO outbox (topic, payload) VALUES ('x', '{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Pool.Exec(ctx, `UPDATE outbox SET attempts = -1`); err == nil {
		t.Fatal("negative attempts accepted")
	}
}

var _ = errors.New

// Two relays running at the same moment (two workers) must send a message to
// the broker once. Found missing by mutation M9 in M9: without SKIP LOCKED
// the money stayed right (a later guard refused the second settlement), but
// the broker got the order twice and no test noticed.
func TestTwoRelaysSendAMessageOnce(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	s := newStub(f)
	s.set(func(broker.Order) (broker.Report, error, bool) {
		time.Sleep(300 * time.Millisecond) // keep the first relay inside its transaction
		return broker.Report{}, nil, false
	})
	a.Broker = s
	pendingBatches(t, a, f, "COMI")

	var wg sync.WaitGroup
	sent := make([]int, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sent[i], errs[i] = a.Relay(context.Background(), 1)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := s.total(); n != 1 {
		t.Fatalf("the broker got the order %d times, want 1", n)
	}
	if sent[0]+sent[1] != 1 {
		t.Fatalf("relays claimed %v messages, want 1 in total", sent)
	}
	if r := outbox(t, a)[0]; !r.Published || r.Attempts != 0 {
		t.Fatalf("message: %+v, want published on the first try", r)
	}
	checkInvariants(t, a)
}
