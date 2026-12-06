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

// Faults are probabilities between 0 and 1.
type Faults struct {
	Reject    float64 // refuse the whole order
	Partial   float64 // fill only some of the shares
	Timeout   float64 // execute, then lose the answer
	Duplicate float64 // send an execution report twice
	MultiFill float64 // split the fill into two executions at different prices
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
}

func NewFake(seed uint64, faults Faults, prices map[string]int64) *Fake {
	return &Fake{
		rng:       rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		faults:    faults,
		prices:    prices,
		done:      map[string]Report{},
		positions: map[string]int64{},
	}
}

// Deposit records cash a customer sent to the broker on our behalf.
func (f *Fake) Deposit(piastres int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions["EGP"] += piastres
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

func (f *Fake) Submit(_ context.Context, o Order) (Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r, ok := f.done[o.ClientID]; ok {
		return r, nil // a retry gets the original answer, nothing executes twice
	}
	price, ok := f.prices[o.Ticker]
	if !ok || o.Shares <= 0 {
		return Report{}, fmt.Errorf("broker: bad order %+v", o)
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
		return Report{}, ErrTimeout
	}
	return r, nil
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
