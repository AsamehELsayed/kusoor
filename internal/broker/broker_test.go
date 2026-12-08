package broker

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func newFake(f Faults) *Fake {
	return NewFake(1, f, map[string]int64{"COMI": 8000})
}

func buy(id string, shares int64) Order {
	return Order{ClientID: id, Ticker: "COMI", Side: "buy", Shares: shares}
}

// Sending the same order twice gets the first answer and executes once.
func TestRetryGetsTheOriginalAnswerAndExecutesOnce(t *testing.T) {
	f := newFake(Faults{})
	first, err := f.Submit(context.Background(), buy("7", 3))
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.Submit(context.Background(), buy("7", 3))
	if err != nil || !reflect.DeepEqual(first, second) {
		t.Fatalf("retry got %+v, %v; first was %+v", second, err, first)
	}
	pos, _ := f.Positions(context.Background())
	if pos["COMI"] != 3*unitsPerShare || pos["EGP"] != -3*8000 {
		t.Fatalf("positions after a retry: %v", pos)
	}
}

// A timeout executes the order and loses the answer. The retry must find the
// work already done.
func TestTimeoutExecutesThenRetryGetsTheAnswer(t *testing.T) {
	f := newFake(Faults{Timeout: 1})
	if _, err := f.Submit(context.Background(), buy("1", 2)); !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v, want ErrTimeout", err)
	}
	f.SetFaults(Faults{})
	rep, err := f.Submit(context.Background(), buy("1", 2))
	if err != nil || len(rep.Execs) != 1 || rep.Execs[0].Units != 2*unitsPerShare {
		t.Fatalf("retry: %+v, %v", rep, err)
	}
	pos, _ := f.Positions(context.Background())
	if pos["COMI"] != 2*unitsPerShare {
		t.Fatalf("executed twice: %v", pos)
	}
}

// A broker that is down executes nothing, so the retry is the first execution.
func TestDownBrokerExecutesNothing(t *testing.T) {
	f := newFake(Faults{Down: 1})
	if _, err := f.Submit(context.Background(), buy("1", 2)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v, want ErrUnavailable", err)
	}
	if pos, _ := f.Positions(context.Background()); pos["COMI"] != 0 || pos["EGP"] != 0 {
		t.Fatalf("a down broker executed: %v", pos)
	}
	f.SetFaults(Faults{})
	if rep, err := f.Submit(context.Background(), buy("1", 2)); err != nil || len(rep.Execs) != 1 {
		t.Fatalf("retry: %+v, %v", rep, err)
	}
	if pos, _ := f.Positions(context.Background()); pos["COMI"] != 2*unitsPerShare {
		t.Fatalf("positions: %v", pos)
	}
}

// A hanging broker returns when the caller's deadline passes, and does not
// freeze the rest of the fake while it hangs.
func TestHangHonoursTheContextAndLocksNothing(t *testing.T) {
	f := newFake(Faults{Hang: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.Submit(ctx, buy("1", 1)); done <- err }()
	time.Sleep(30 * time.Millisecond)
	if _, err := f.Positions(context.Background()); err != nil { // must not block
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want DeadlineExceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Submit ignored the deadline")
	}
	if pos, _ := f.Positions(context.Background()); pos["COMI"] != 0 {
		t.Fatalf("a hung order executed: %v", pos)
	}
}

func TestErrorClassification(t *testing.T) {
	f := newFake(Faults{})
	_, unknown := f.Submit(context.Background(), Order{ClientID: "9", Ticker: "NOPE", Side: "buy", Shares: 1})
	_, zero := f.Submit(context.Background(), buy("10", 0))
	cases := map[string]struct {
		err       error
		transient bool
	}{
		"unknown ticker":    {unknown, false},
		"zero shares":       {zero, false},
		"timeout":           {ErrTimeout, true},
		"unavailable":       {ErrUnavailable, true},
		"deadline":          {context.DeadlineExceeded, true},
		"wrapped timeout":   {fmt.Errorf("send: %w", ErrTimeout), true},
		"something unknown": {errors.New("weird"), true}, // unknown means maybe executed: never give the money back
	}
	for name, c := range cases {
		if got := IsTransient(c.err); got != c.transient {
			t.Errorf("%s: IsTransient = %v, want %v (%v)", name, got, c.transient, c.err)
		}
	}
	if !errors.Is(unknown, ErrPermanent) || !errors.Is(zero, ErrPermanent) {
		t.Fatalf("bad orders must be ErrPermanent: %v, %v", unknown, zero)
	}
}

// The same seed and the same calls give the same faults.
func TestFaultsAreReproducibleFromTheSeed(t *testing.T) {
	faults := Faults{Reject: 0.2, Partial: 0.3, Timeout: 0.2, Duplicate: 0.3, MultiFill: 0.3, Down: 0.1}
	run := func() []string {
		f := NewFake(42, faults, map[string]int64{"COMI": 8000})
		var out []string
		for i := 0; i < 60; i++ {
			rep, err := f.Submit(context.Background(), buy(fmt.Sprint(i), int64(i%5+1)))
			out = append(out, fmt.Sprintf("%+v|%v", rep, err))
		}
		return out
	}
	if a, b := run(), run(); !reflect.DeepEqual(a, b) {
		t.Fatal("two runs with the same seed differ")
	}
}

// What the broker holds changes by exactly what was executed.
func TestPositionsFollowExecutions(t *testing.T) {
	f := newFake(Faults{MultiFill: 1})
	rep, err := f.Submit(context.Background(), buy("1", 4))
	if err != nil {
		t.Fatal(err)
	}
	var units, cost int64
	for _, e := range rep.Execs {
		units += e.Units
		cost += e.Cost
	}
	pos, _ := f.Positions(context.Background())
	if pos["COMI"] != units || pos["EGP"] != -cost || units != 4*unitsPerShare {
		t.Fatalf("positions %v after executions %+v", pos, rep.Execs)
	}
	sell, _ := f.Submit(context.Background(), Order{ClientID: "2", Ticker: "COMI", Side: "sell", Shares: 4})
	var su, sc int64
	for _, e := range sell.Execs {
		su += e.Units
		sc += e.Cost
	}
	pos, _ = f.Positions(context.Background())
	if pos["COMI"] != units-su || pos["EGP"] != -cost+sc {
		t.Fatalf("positions %v after selling", pos)
	}
}

func TestDepositOnceCountsEachKeyOnce(t *testing.T) {
	f := newFake(Faults{})
	for i := 0; i < 3; i++ {
		if err := f.DepositOnce("k1", 500); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.DepositOnce("k1", 501); !errors.Is(err, ErrDepositMismatch) {
		t.Fatalf("other amount: %v", err)
	}
	if err := f.DepositOnce("k2", 100); err != nil {
		t.Fatal(err)
	}
	pos, _ := f.Positions(context.Background())
	if pos["EGP"] != 600 {
		t.Fatalf("broker cash %d, want 600", pos["EGP"])
	}
}
