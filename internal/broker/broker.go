// Package broker: the broker interface and a fake broker with seeded faults.
package broker

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
)

const unitsPerShare = 1_000_000

// Order is what we send: whole shares only. ClientID is our broker_order id,
// so sending the same order twice is recognised as a retry.
type Order struct {
	ClientID string
	Ticker   string
	Side     string // "buy" or "sell"
	Shares   int64
}

type Exec struct {
	ID    string // the broker's execution id, unique
	Units int64
	Cost  int64 // piastres
}

type Report struct {
	Rejected bool
	Execs    []Exec // may contain the same Exec twice: callers must deduplicate
}

type Broker interface {
	Submit(ctx context.Context, o Order) (Report, error)
	// Positions is what the broker says it holds for us: units per ticker and
	// piastres under "EGP".
	Positions(ctx context.Context) (map[string]int64, error)
}

// ErrTimeout simulates a lost answer: the broker did the work but we never heard.
var ErrTimeout = errors.New("broker: timeout")

// ErrUnavailable: the broker could not be reached and did nothing.
var ErrUnavailable = errors.New("broker: unavailable")

// ErrPermanent: the broker refuses this order for good (unknown ticker, bad
// size). Sending it again can never work.
var ErrPermanent = errors.New("broker: order refused for good")

// IsTransient reports whether sending the same order again may work. Only
// ErrPermanent says no. Anything else, even an error we do not recognise,
// counts as transient: the broker may have executed, so giving up and
// returning the customers' money could leave us holding shares nobody paid for.
func IsTransient(err error) bool { return !errors.Is(err, ErrPermanent) }

// Faults are probabilities between 0 and 1.
type Faults struct {
	Reject    float64 // refuse the whole order
	Partial   float64 // fill only some of the shares
	Timeout   float64 // execute, then lose the answer
	Duplicate float64 // send an execution report twice
	MultiFill float64 // split the fill into two executions at different prices
	Down      float64 // unreachable: nothing executes, the caller gets ErrUnavailable
	Hang      float64 // never answers: Submit waits until the caller's context ends
}

// Fake is an in-memory broker. The same seed and the same call order give the
// same faults, which makes failures reproducible in tests.
type Fake struct {
	mu        sync.Mutex
	rng       *rand.Rand
	faults    Faults
	prices    map[string]int64 // piastres per share
	done      map[string]Report
	positions map[string]int64
	nextExec  int
	deposits  map[string]int64
}

func NewFake(seed uint64, faults Faults, prices map[string]int64) *Fake {
	return &Fake{
		rng:       rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		faults:    faults,
		prices:    prices,
		done:      map[string]Report{},
		positions: map[string]int64{},
		deposits:  map[string]int64{},
	}
}

// SetFaults changes the fault probabilities, for example to let a broker
// "recover" in the middle of a test.
func (f *Fake) SetFaults(faults Faults) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = faults
}

// Deposit records cash a customer sent to the broker on our behalf.
func (f *Fake) Deposit(piastres int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions["EGP"] += piastres
}

// ErrDepositMismatch: the key was used before with another amount.
var ErrDepositMismatch = errors.New("broker: deposit key already used with a different amount")

// DepositOnce records a customer deposit under a key. The same key with the
// same amount again does nothing, so a retried request cannot count twice.
func (f *Fake) DepositOnce(key string, piastres int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if old, ok := f.deposits[key]; ok {
		if old != piastres {
			return ErrDepositMismatch
		}
		return nil
	}
	f.deposits[key] = piastres
	f.positions["EGP"] += piastres
	return nil
}

// Hold records shares of a ticker that customers already hold at the broker.
func (f *Fake) Hold(ticker string, units int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions[ticker] += units
}

// SetPrice moves the market.
func (f *Fake) SetPrice(ticker string, piastres int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prices[ticker] = piastres
}

func (f *Fake) chance(p float64) bool { return p > 0 && f.rng.Float64() < p }

func (f *Fake) Submit(ctx context.Context, o Order) (Report, error) {
	f.mu.Lock()
	r, err, wait := f.submit(o)
	f.mu.Unlock()
	if wait {
		// A hung broker: wait for the caller to give up, holding no lock.
		<-ctx.Done()
		return Report{}, ctx.Err()
	}
	return r, err
}

// submit runs with f.mu held. wait=true means the broker hangs.
func (f *Fake) submit(o Order) (_ Report, _ error, wait bool) {
	price, ok := f.prices[o.Ticker]
	if !ok || o.Shares <= 0 {
		return Report{}, fmt.Errorf("%w: %+v", ErrPermanent, o), false
	}
	if f.chance(f.faults.Down) {
		return Report{}, ErrUnavailable, false
	}
	if f.chance(f.faults.Hang) {
		return Report{}, nil, true
	}
	if r, ok := f.done[o.ClientID]; ok {
		return r, nil, false // a retry gets the original answer, nothing executes twice
	}

	var r Report
	switch {
	case f.chance(f.faults.Reject):
		r.Rejected = true
	default:
		shares := o.Shares
		if f.chance(f.faults.Partial) {
			shares = f.rng.Int64N(o.Shares) + 1
		}
		parts := []int64{shares}
		if shares > 1 && f.chance(f.faults.MultiFill) {
			first := f.rng.Int64N(shares-1) + 1
			parts = []int64{first, shares - first}
		}
		for i, n := range parts {
			p := price + int64(i)*price/100 // the second part fills 1% higher
			f.nextExec++
			e := Exec{ID: fmt.Sprintf("X%06d", f.nextExec), Units: n * unitsPerShare, Cost: n * p}
			r.Execs = append(r.Execs, e)
			if o.Side == "buy" {
				f.positions[o.Ticker] += e.Units
				f.positions["EGP"] -= e.Cost
			} else {
				f.positions[o.Ticker] -= e.Units
				f.positions["EGP"] += e.Cost
			}
		}
		if len(r.Execs) > 0 && f.chance(f.faults.Duplicate) {
			r.Execs = append(r.Execs, r.Execs[0])
		}
	}
	f.done[o.ClientID] = r
	if f.chance(f.faults.Timeout) {
		return Report{}, ErrTimeout, false
	}
	return r, nil, false
}

// Reports is what the fake broker actually did, per ClientID: the first
// answer to each order, which a retry gets again. Checkers outside the system
// use it as the truth about executions.
func (f *Fake) Reports() map[string]Report {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]Report, len(f.done))
	for k, r := range f.done {
		r.Execs = append([]Exec(nil), r.Execs...)
		out[k] = r
	}
	return out
}

func (f *Fake) Positions(context.Context) (map[string]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int64, len(f.positions))
	for k, v := range f.positions {
		out[k] = v
	}
	return out, nil
}
