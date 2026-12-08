package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"

	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
)

// cleanFlow funds the house, lets two users buy COMI, and settles the batch.
func cleanFlow(t *testing.T, a *App, f *broker.Fake) {
	t.Helper()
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
}

func statusOf(res ReconcileResult, asset string) string {
	for _, r := range res.Rows {
		if r.Asset == asset {
			return r.Status
		}
	}
	return "missing"
}

func reconcile(t *testing.T, a *App) ReconcileResult {
	t.Helper()
	res, err := a.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// hookBroker lets a test act at the moment the broker is read.
type hookBroker struct {
	broker.Broker
	onPositions func() error
}

func (h hookBroker) Positions(ctx context.Context) (map[string]int64, error) {
	if h.onPositions != nil {
		if err := h.onPositions(); err != nil {
			return nil, err
		}
	}
	return h.Broker.Positions(ctx)
}

func TestReconcileCleanFlowMatches(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	cleanFlow(t, a, f)
	res := reconcile(t, a)
	for _, r := range res.Rows {
		if r.Status != "match" {
			t.Fatalf("%s is %s, want match", r.Asset, r.Status)
		}
	}
	if len(res.Rows) == 0 || len(res.Halted) != 0 || len(res.Drifted) != 0 || len(res.ExecMismatch) != 0 {
		t.Fatalf("unexpected result %+v", res)
	}
}

// A share we do not know about at the broker: that ticker stops, the others go on.
func TestMismatchHaltsOnlyThatTicker(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	f.Hold("COMI", 1_000_000)
	res := reconcile(t, a)
	if statusOf(res, "COMI") != "mismatch" || statusOf(res, "EGP") != "match" {
		t.Fatalf("got %+v", res.Rows)
	}
	if len(res.Halted) != 1 || res.Halted[0] != "COMI" {
		t.Fatalf("halted %v, want [COMI]", res.Halted)
	}
	deposit(t, a, f, 3, 100_000, "u3")
	oc, err := a.PlaceOrder(ctx, 3, "c", engine.Buy, "COMI", 10_000)
	if err != nil {
		t.Fatal(err)
	}
	of, err := a.PlaceOrder(ctx, 3, "f", engine.Buy, "FWRY", 10_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunBatches(ctx); err != nil {
		t.Fatal(err)
	}
	q := db.New(a.Pool)
	if o, _ := q.GetOrder(ctx, oc.ID); o.Status != "open" {
		t.Fatalf("COMI order is %s, want open (halted)", o.Status)
	}
	if o, _ := q.GetOrder(ctx, of.ID); o.Status == "open" {
		t.Fatal("FWRY order should have been batched")
	}
}

func TestCashMismatchHaltsEverything(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	f.Deposit(5)
	res := reconcile(t, a)
	if statusOf(res, "EGP") != "mismatch" {
		t.Fatalf("got %+v", res.Rows)
	}
	deposit(t, a, f, 3, 100_000, "u3")
	for i, tk := range []string{"COMI", "FWRY"} {
		if _, err := a.PlaceOrder(ctx, 3, fmt.Sprint("k", i), engine.Buy, tk, 10_000); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := a.RunBatches(ctx)
	if err != nil || len(ids) != 0 {
		t.Fatalf("batches %v err %v, want none", ids, err)
	}
}

// The broker executed but the answer was lost: not a difference yet.
func TestInFlightIsNotAMismatch(t *testing.T) {
	a, f := setup(t, broker.Faults{Timeout: 1}, 1)
	ctx := context.Background()
	if err := a.FundHouse(ctx, 1_000_000, "h"); err != nil {
		t.Fatal(err)
	}
	f.Deposit(1_000_000)
	deposit(t, a, f, 1, 50_000, "mona")
	if _, err := a.PlaceOrder(ctx, 1, "b", engine.Buy, "COMI", 50_000); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Relay(ctx, 1); err != nil {
		t.Fatal(err)
	}
	res := reconcile(t, a)
	if statusOf(res, "COMI") != "in_flight" || statusOf(res, "EGP") != "in_flight" {
		t.Fatalf("got %+v", res.Rows)
	}
	if len(res.Halted) != 0 {
		t.Fatalf("halted %v while in flight", res.Halted)
	}
	f.SetFaults(broker.Faults{})
	if _, err := a.Relay(ctx, 10); err != nil {
		t.Fatal(err)
	}
	for _, r := range reconcile(t, a).Rows {
		if r.Status != "match" {
			t.Fatalf("after settling: %s is %s", r.Asset, r.Status)
		}
	}
}

// A posting that lands while the broker is being read makes the two views
// different moments. One such race is retried; a permanent one is "stale".
func TestPostingDuringBrokerReadIsRetriedOrStale(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	var calls atomic.Int64
	a.Broker = hookBroker{Broker: f, onPositions: func() error {
		if calls.Add(1) == 1 {
			if err := a.Deposit(ctx, 9, 100, "race1"); err != nil {
				return err
			}
			f.Deposit(100)
		}
		return nil
	}}
	for _, r := range reconcile(t, a).Rows {
		if r.Status != "match" {
			t.Fatalf("one race should be retried away: %s is %s", r.Asset, r.Status)
		}
	}
	var n atomic.Int64
	a.Broker = hookBroker{Broker: f, onPositions: func() error {
		return a.Deposit(ctx, 9, 1, fmt.Sprint("always", n.Add(1)))
	}}
	res := reconcile(t, a)
	if statusOf(res, "EGP") != "stale" || len(res.Halted) != 0 {
		t.Fatalf("got %+v halted %v", res.Rows, res.Halted)
	}
}

func TestTotalsComeFromJournalNotCachedBalance(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	if _, err := a.Pool.Exec(ctx, `UPDATE balances SET available = available + 7 WHERE account_id = (SELECT min(account_id) FROM balances)`); err != nil {
		t.Fatal(err)
	}
	res := reconcile(t, a)
	if len(res.Drifted) != 1 {
		t.Fatalf("drifted %v, want one account", res.Drifted)
	}
	for _, r := range res.Rows {
		if r.Status != "match" {
			t.Fatalf("a corrupt cache changed the totals: %s is %s", r.Asset, r.Status)
		}
	}
}

func TestExecutionsMustAgreeWithSettlementEntry(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	if _, err := a.Pool.Exec(ctx, `INSERT INTO executions (broker_order_id, broker_exec_id, units, cost)
		SELECT id, 'FORGED', 1, 1 FROM broker_orders LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	res := reconcile(t, a)
	if len(res.ExecMismatch) != 1 {
		t.Fatalf("exec mismatches %v, want one batch", res.ExecMismatch)
	}
}

func TestRunsAreGroupedAndRecordIsAppendOnly(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	r1, r2 := reconcile(t, a), reconcile(t, a)
	if r1.RunID == 0 || r1.RunID == r2.RunID {
		t.Fatalf("run ids %d and %d", r1.RunID, r2.RunID)
	}
	var distinct, rows int
	_ = a.Pool.QueryRow(ctx, `SELECT count(DISTINCT run_id), count(*) FROM reconciliations WHERE run_id = $1`, r1.RunID).Scan(&distinct, &rows)
	if distinct != 1 || rows != len(r1.Rows) {
		t.Fatalf("run %d: %d ids over %d rows, want 1 over %d", r1.RunID, distinct, rows, len(r1.Rows))
	}
	if _, err := a.Pool.Exec(ctx, `UPDATE reconciliations SET diff = 0`); err == nil {
		t.Fatal("updating the record should fail")
	}
	if _, err := a.Pool.Exec(ctx, `DELETE FROM reconciliations`); err == nil {
		t.Fatal("deleting from the record should fail")
	}
	if _, err := a.Pool.Exec(ctx, `INSERT INTO reconciliations (run_id, asset, our_total, broker_total, diff, status) VALUES (1,'X',0,0,0,'bogus')`); err == nil {
		t.Fatal("a made-up status should be refused")
	}
}

func TestRepeatedMismatchKeepsOneOpenHalt(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	f.Hold("COMI", 1_000_000)
	reconcile(t, a)
	res := reconcile(t, a)
	if statusOf(res, "COMI") != "mismatch" {
		t.Fatal("the second run must still record the mismatch")
	}
	halts, err := db.New(a.Pool).OpenHalts(ctx)
	if err != nil || len(halts) != 1 {
		t.Fatalf("open halts %v (%v), want 1", halts, err)
	}
}

func TestResolveHalt(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	f.Hold("COMI", 1_000_000)
	reconcile(t, a)
	if err := a.ResolveHalt(ctx, "COMI", "  "); !errors.Is(err, ErrBadOrder) {
		t.Fatalf("empty note: %v", err)
	}
	f.Hold("COMI", -1_000_000) // the cause was found and fixed at the broker
	if err := a.ResolveHalt(ctx, "COMI", "extra share was a test fill"); err != nil {
		t.Fatal(err)
	}
	if err := a.ResolveHalt(ctx, "COMI", "again"); !errors.Is(err, ErrNoHalt) {
		t.Fatalf("second resolve: %v", err)
	}
	deposit(t, a, f, 3, 100_000, "u3")
	if _, err := a.PlaceOrder(ctx, 3, "c", engine.Buy, "COMI", 10_000); err != nil {
		t.Fatal(err)
	}
	if ids, err := a.RunBatches(ctx); err != nil || len(ids) != 1 {
		t.Fatalf("batches %v err %v, want 1", ids, err)
	}
}

func TestBrokerErrorWritesNothing(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	boom := errors.New("broker down")
	a.Broker = hookBroker{Broker: f, onPositions: func() error { return boom }}
	var before, after int
	_ = a.Pool.QueryRow(ctx, `SELECT count(*) FROM reconciliations`).Scan(&before)
	if _, err := a.Reconcile(ctx); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	_ = a.Pool.QueryRow(ctx, `SELECT count(*) FROM reconciliations`).Scan(&after)
	if before != after {
		t.Fatalf("rows %d -> %d", before, after)
	}
	if !strings.Contains(fmt.Sprint(boom), "down") {
		t.Fatal("unreachable")
	}
}

// A rejected batch has no broker lines in its settlement entry. Executions
// recorded against it must still be caught (an inner join would skip it).
func TestExecutionsOnRejectedBatchAreCaught(t *testing.T) {
	a, f := setup(t, broker.Faults{Reject: 1}, 1)
	ctx := context.Background()
	cleanFlow(t, a, f)
	var rejected int
	_ = a.Pool.QueryRow(ctx, `SELECT count(*) FROM broker_orders WHERE status = 'rejected'`).Scan(&rejected)
	if rejected != 1 {
		t.Fatalf("setup: %d rejected broker orders, want 1", rejected)
	}
	if res := reconcile(t, a); len(res.ExecMismatch) != 0 {
		t.Fatalf("clean rejected batch flagged: %v", res.ExecMismatch)
	}
	if _, err := a.Pool.Exec(ctx, `INSERT INTO executions (broker_order_id, broker_exec_id, units, cost)
		SELECT id, 'FORGED2', 1, 1 FROM broker_orders LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	if res := reconcile(t, a); len(res.ExecMismatch) != 1 {
		t.Fatalf("exec mismatches %v, want the rejected batch", res.ExecMismatch)
	}
}

// Two snapshots with the same newest entry id but different totals are not the
// same moment (an older entry committed late).
func TestSameMomentComparesTotals(t *testing.T) {
	a := snapshot{ours: map[string]int64{"EGP": 100}, inflight: map[string]bool{}, mark: 11}
	b := snapshot{ours: map[string]int64{"EGP": 110}, inflight: map[string]bool{}, mark: 11}
	if a.sameMoment(b) {
		t.Fatal("different totals must not count as the same moment")
	}
	if !a.sameMoment(a) {
		t.Fatal("identical snapshots are the same moment")
	}
}

func TestCheckedSub(t *testing.T) {
	if d, ok := checkedSub(5, 3); d != 2 || !ok {
		t.Fatalf("got %d %v", d, ok)
	}
	if d, ok := checkedSub(math.MaxInt64, -1); ok || d != math.MaxInt64 {
		t.Fatalf("overflow up: %d %v", d, ok)
	}
	if d, ok := checkedSub(math.MinInt64, 1); ok || d != math.MinInt64 {
		t.Fatalf("overflow down: %d %v", d, ok)
	}
}

func TestAlreadyHaltedAssetIsNotReportedAgain(t *testing.T) {
	a, f := setup(t, broker.Faults{}, 1)
	cleanFlow(t, a, f)
	f.Hold("COMI", 1_000_000)
	if r := reconcile(t, a); len(r.Halted) != 1 {
		t.Fatalf("first run halted %v", r.Halted)
	}
	if r := reconcile(t, a); len(r.Halted) != 0 {
		t.Fatalf("second run reported %v again", r.Halted)
	}
}
