package engine

import (
	"math/big"
	"testing"

	"pgregory.net/rapid"
)

// Numbers from the worked example in the project deck.
func TestDeckExample(t *testing.T) {
	p := Price{Cost: 64120, Units: 8_000_000} // 8 shares for 641.20 EGP
	if got := QtyForAmount(20000, p); got != 2495321 {
		t.Fatalf("Mona qty = %d, want 2495321", got)
	}
	if got := CostHalfEven(1500000, p); got != 12022 {
		t.Fatalf("Sara proceeds = %d, want 12022", got)
	}
}

func TestAllocateExamples(t *testing.T) {
	cases := []struct {
		units int64
		req   []int64
		want  []int64
	}{
		{2_000_000, []int64{1_000_000, 1_000_000, 1_000_000}, []int64{666667, 666667, 666666}},
		{10, []int64{1, 1, 1}, []int64{1, 1, 1}},
		{10, []int64{4, 3, 3, 0}, []int64{4, 3, 3, 0}},
		{1, []int64{5, 5}, []int64{1, 0}}, // tie goes to the oldest
	}
	for _, c := range cases {
		got := Allocate(c.units, c.req)
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("Allocate(%d,%v) = %v, want %v", c.units, c.req, got, c.want)
			}
		}
	}
}

// Banker's rounding checked against an exact rational reference.
func TestCostHalfEvenMatchesReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		qty := rapid.Int64Range(0, 1e12).Draw(t, "qty")
		p := Price{Cost: rapid.Int64Range(1, 1e10).Draw(t, "cost"), Units: rapid.Int64Range(1, 1e9).Draw(t, "units")}
		exact := new(big.Rat).SetFrac(mul(qty, p.Cost), big.NewInt(p.Units))
		fl := new(big.Int).Quo(exact.Num(), exact.Denom())
		frac := new(big.Rat).Sub(exact, new(big.Rat).SetInt(fl))
		half := big.NewRat(1, 2)
		want := new(big.Int).Set(fl)
		if c := frac.Cmp(half); c > 0 || (c == 0 && fl.Bit(0) == 1) {
			want.Add(want, big.NewInt(1))
		}
		if got := CostHalfEven(qty, p); got != want.Int64() {
			t.Fatalf("CostHalfEven(%d,%v) = %d, want %s", qty, p, got, want)
		}
	})
}

func TestAllocateProperties(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		req := rapid.SliceOfN(rapid.Int64Range(0, 1e9), 0, 50).Draw(t, "req")
		units := rapid.Int64Range(0, 6e10).Draw(t, "units")
		out := Allocate(units, req)
		var total, sum int64
		for i := range req {
			total += req[i]
			sum += out[i]
			if out[i] < 0 || out[i] > req[i] {
				t.Fatalf("request %d got %d of %d", i, out[i], req[i])
			}
		}
		if want := min(units, total); sum != want {
			t.Fatalf("allocated %d, want %d", sum, want)
		}
	})
}

func genBatch(t *rapid.T) ([]BuyOrder, []SellOrder, Price, int64) {
	buys := make([]BuyOrder, rapid.IntRange(0, 20).Draw(t, "nb"))
	for i := range buys {
		buys[i] = BuyOrder{ID: int64(i + 1), Amount: rapid.Int64Range(1, 5_000_000).Draw(t, "amt")}
	}
	sells := make([]SellOrder, rapid.IntRange(0, 20).Draw(t, "ns"))
	for i := range sells {
		sells[i] = SellOrder{ID: int64(100 + i), Qty: rapid.Int64Range(1, 50_000_000).Draw(t, "qty")}
	}
	ref := PerShare(rapid.Int64Range(100, 1_000_000).Draw(t, "ref"))
	house := rapid.Int64Range(0, 3_000_000).Draw(t, "house")
	return buys, sells, ref, house
}

// The core money invariants, for random batches and random broker behaviour.
func TestSettleConservesEverything(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		buys, sells, ref, house := genBatch(t)
		plan, err := PlanBatch(buys, sells, ref, house)
		if err != nil {
			t.Fatal(err)
		}
		var fill Fill
		if plan.BrokerShares > 0 {
			shares := rapid.Int64Range(0, plan.BrokerShares).Draw(t, "filled") // partial fills and rejects
			fill.Units = shares * UnitsPerShare
			if fill.Units > 0 {
				// The broker price can drift up to 5% from the reference.
				per := ref.Cost * rapid.Int64Range(95, 105).Draw(t, "drift") / 100
				fill.Cost = per * shares
			}
		}
		// Must never fail, whatever the broker did: a batch that cannot settle
		// would leave customer money stuck.
		s, err := Settle(buys, sells, plan, fill, ref, house)
		if err != nil {
			t.Fatal(err)
		}

		var units, cash int64 // net change for customers
		for i, o := range s.Orders {
			if o.Side == Buy {
				b := buys[i]
				if o.Cash > b.Amount || o.Refund < 0 || o.Cash+o.Refund != b.Amount {
					t.Fatalf("buy %d: paid %d refund %d of %d", b.ID, o.Cash, o.Refund, b.Amount)
				}
				if o.Units > QtyForAmount(b.Amount, s.Price) {
					t.Fatalf("buy %d got more units than paid for", b.ID)
				}
				units += o.Units
				cash -= o.Cash
			} else {
				so := sells[i-len(buys)]
				if o.Units < 0 || o.Units > so.Qty || o.Units+o.Refund != so.Qty {
					t.Fatalf("sell %d: sold %d of %d", so.ID, o.Units, so.Qty)
				}
				units -= o.Units
				cash += o.Cash
			}
		}
		// Invariant 1: each asset sums to zero across customers, house and broker.
		if units+s.HouseUnits-s.BrokerUnits != 0 {
			t.Fatalf("units do not balance: customers %d house %d broker %d", units, s.HouseUnits, s.BrokerUnits)
		}
		if cash+s.HouseCash-s.BrokerCash != 0 {
			t.Fatalf("cash does not balance: customers %d house %d broker %d", cash, s.HouseCash, s.BrokerCash)
		}
		if house+s.HouseUnits < 0 {
			t.Fatalf("house inventory went negative")
		}
	})
}

// With no price drift the house keeps less than one share per batch. With
// drift it can keep more: that is open decision D1 in docs/study.
func TestHouseKeepsOnlyAFractionWithoutDrift(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		buys, sells, ref, house := genBatch(t)
		plan, _ := PlanBatch(buys, sells, ref, house)
		fill := Fill{Units: plan.BrokerShares * UnitsPerShare, Cost: plan.BrokerShares * ref.Cost}
		s, err := Settle(buys, sells, plan, fill, ref, house)
		if err != nil {
			t.Fatal(err)
		}
		if s.HouseUnits >= UnitsPerShare {
			t.Fatalf("house gained %d units without drift", s.HouseUnits)
		}
	})
}

func TestNoOverflowNearLimits(t *testing.T) {
	// 10 billion EGP at 1 piastre per share would overflow int64 without big.Int.
	p := Price{Cost: 1, Units: UnitsPerShare}
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected a panic for a result that does not fit")
		}
	}()
	QtyForAmount(1<<62, p)
}
