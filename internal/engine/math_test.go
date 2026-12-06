package engine

import (
	"errors"
	"math"
	"math/big"
	"testing"

	"pgregory.net/rapid"
)

type fataler interface {
	Helper()
	Fatal(args ...any)
}

func mustQty(t fataler, amount int64, p Price) int64 {
	t.Helper()
	q, err := QtyForAmount(amount, p)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func mustCost(t fataler, qty int64, p Price) int64 {
	t.Helper()
	c, err := CostHalfEven(qty, p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustAlloc(t fataler, units int64, req []int64) []int64 {
	t.Helper()
	out, err := Allocate(units, req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Ties go to the even piastre: 0.5 -> 0, 1.5 -> 2, 2.5 -> 2, 3.5 -> 4.
func TestBankersRoundingTies(t *testing.T) {
	p := Price{Cost: 1, Units: 2} // qty units cost qty/2 piastres
	cases := []struct{ qty, want int64 }{{1, 0}, {3, 2}, {5, 2}, {7, 4}, {2, 1}, {4, 2}}
	for _, c := range cases {
		if got := mustCost(t, c.qty, p); got != c.want {
			t.Fatalf("CostHalfEven(%d) = %d, want %d", c.qty, got, c.want)
		}
	}
	// Just above and just below a tie.
	p = Price{Cost: 1, Units: 4} // 1 unit = 0.25, 3 units = 0.75
	if got := mustCost(t, 1, p); got != 0 {
		t.Fatalf("0.25 -> %d, want 0", got)
	}
	if got := mustCost(t, 3, p); got != 1 {
		t.Fatalf("0.75 -> %d, want 1", got)
	}
}

func TestInvalidPriceIsAnErrorNotAPanic(t *testing.T) {
	for _, p := range []Price{{0, 1}, {1, 0}, {0, 0}, {-1, 5}, {5, -1}} {
		if _, err := QtyForAmount(100, p); !errors.Is(err, ErrInvalidPrice) {
			t.Fatalf("QtyForAmount with %v: err = %v", p, err)
		}
		if _, err := CostHalfEven(100, p); !errors.Is(err, ErrInvalidPrice) {
			t.Fatalf("CostHalfEven with %v: err = %v", p, err)
		}
	}
}

func TestNegativeInputsAreRejected(t *testing.T) {
	p := PerShare(8000)
	if _, err := QtyForAmount(-1, p); !errors.Is(err, ErrNegative) {
		t.Fatalf("QtyForAmount(-1): %v", err)
	}
	if _, err := CostHalfEven(-1, p); !errors.Is(err, ErrNegative) {
		t.Fatalf("CostHalfEven(-1): %v", err)
	}
	if _, err := Allocate(-1, []int64{1}); !errors.Is(err, ErrNegative) {
		t.Fatalf("Allocate(units<0): %v", err)
	}
	if _, err := Allocate(5, []int64{3, -1}); !errors.Is(err, ErrNegative) {
		t.Fatalf("Allocate(req<0): %v", err)
	}
}

func TestOverflowIsAnErrorNotAPanic(t *testing.T) {
	// A result that does not fit in int64.
	if _, err := QtyForAmount(1<<62, Price{Cost: 1, Units: UnitsPerShare}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("QtyForAmount: err = %v", err)
	}
	if _, err := CostHalfEven(math.MaxInt64, Price{Cost: math.MaxInt64, Units: 1}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("CostHalfEven: err = %v", err)
	}
	// Requests whose sum does not fit.
	if _, err := Allocate(10, []int64{math.MaxInt64, 1}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("Allocate: err = %v", err)
	}
	// Large intermediate products must still work: the product overflows int64
	// but the result fits.
	p := Price{Cost: 1 << 40, Units: 1 << 40}
	if got := mustQty(t, 1<<40, p); got != 1<<40 {
		t.Fatalf("large exact product = %d", got)
	}
}

func TestCeilDivDoesNotOverflow(t *testing.T) {
	if got := ceilDiv(math.MaxInt64, UnitsPerShare); got != math.MaxInt64/UnitsPerShare+1 {
		t.Fatalf("ceilDiv(max, 1e6) = %d", got)
	}
	for _, c := range []struct{ a, b, want int64 }{{0, 5, 0}, {1, 5, 1}, {5, 5, 1}, {6, 5, 2}} {
		if got := ceilDiv(c.a, c.b); got != c.want {
			t.Fatalf("ceilDiv(%d,%d) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func genPrice(t *rapid.T) Price {
	return Price{Cost: rapid.Int64Range(1, 1e10).Draw(t, "cost"), Units: rapid.Int64Range(1, 1e9).Draw(t, "units")}
}

// QtyForAmount equals floor(amount * units / cost), computed with big.Rat.
func TestQtyForAmountMatchesReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		amount := rapid.Int64Range(0, 1e12).Draw(t, "amount")
		p := genPrice(t)
		q := new(big.Int).Quo(mul(amount, p.Units), big.NewInt(p.Cost))
		got, err := QtyForAmount(amount, p)
		if q.IsInt64() {
			if err != nil || got != q.Int64() {
				t.Fatalf("QtyForAmount(%d,%v) = %d,%v want %s", amount, p, got, err, q)
			}
		} else if !errors.Is(err, ErrOverflow) {
			t.Fatalf("expected overflow, got %d,%v", got, err)
		}
	})
}

// Invariant 3: a buyer is never charged more than they reserved.
func TestBuyerNeverPaysMoreThanReserved(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		amount := rapid.Int64Range(0, 1e12).Draw(t, "amount")
		p := genPrice(t)
		qty, err := QtyForAmount(amount, p)
		if err != nil {
			t.Skip()
		}
		cost, err := CostHalfEven(qty, p)
		if err != nil {
			t.Fatal(err)
		}
		if cost > amount {
			t.Fatalf("amount %d bought %d units costing %d at %v", amount, qty, cost, p)
		}
	})
}

// Each share is the floor or the ceiling of its exact proportional share, and
// older requests win ties.
func TestAllocateFairness(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		req := rapid.SliceOfN(rapid.Int64Range(0, 1e9), 1, 30).Draw(t, "req")
		units := rapid.Int64Range(0, 3e10).Draw(t, "units")
		out := mustAlloc(t, units, req)
		var total int64
		for _, r := range req {
			total += r
		}
		if units >= total {
			return
		}
		for i, r := range req {
			fl := new(big.Int).Quo(mul(units, r), big.NewInt(total)).Int64()
			if out[i] != fl && out[i] != fl+1 {
				t.Fatalf("req %d: got %d, exact floor %d", i, out[i], fl)
			}
		}
	})
}

// Equal requests get units differing by at most one, extra units to the oldest.
func TestAllocateEqualRequestsOldestFirst(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 20).Draw(t, "n")
		each := rapid.Int64Range(1, 1e6).Draw(t, "each")
		units := rapid.Int64Range(0, int64(n)*each).Draw(t, "units")
		req := make([]int64, n)
		for i := range req {
			req[i] = each
		}
		out := mustAlloc(t, units, req)
		for i := 1; i < n; i++ {
			if out[i] > out[i-1] || out[i-1]-out[i] > 1 {
				t.Fatalf("not oldest-first: %v", out)
			}
		}
	})
}

// Allocate must not modify its input.
func TestAllocateDoesNotMutateInput(t *testing.T) {
	req := []int64{5, 3, 2}
	_ = mustAlloc(t, 4, req)
	if req[0] != 5 || req[1] != 3 || req[2] != 2 {
		t.Fatalf("input changed: %v", req)
	}
}
