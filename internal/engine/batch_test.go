package engine

import (
	"errors"
	"math"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// With a safety margin, a broker price anywhere between the reference and
// reference+margin still leaves the house with less than one share.
func TestMarginAbsorbsUpwardDrift(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		buys, sells, ref, house := genBatch(t)
		margin := rapid.Int64Range(1, 300).Draw(t, "margin")
		plan, err := PlanBatch(buys, sells, ref, house, margin)
		if err != nil {
			t.Fatal(err)
		}
		var fill Fill
		if plan.BrokerShares > 0 && plan.BrokerSide == Buy {
			drift := rapid.Int64Range(0, margin).Draw(t, "drift")
			// Exact ratio: no rounding of the per-share price, so the drift
			// really stays inside the margin.
			fill = Fill{Units: plan.BrokerShares * UnitsPerShare, Cost: plan.BrokerShares * ref.Cost * (10_000 + drift) / 10_000}
		} else if plan.BrokerShares > 0 {
			fill = Fill{Units: plan.BrokerShares * UnitsPerShare, Cost: plan.BrokerShares * ref.Cost}
		}
		s, err := Settle(buys, sells, plan, fill, ref, house)
		if err != nil {
			t.Fatal(err)
		}
		if s.HouseUnits >= UnitsPerShare {
			t.Fatalf("house gained %d units with drift inside the margin", s.HouseUnits)
		}
	})
}

// The problem the margin solves (decision ق١): without it, a 1% higher broker
// price leaves the house holding whole shares.
func TestNoMarginLeavesHouseHoldingShares(t *testing.T) {
	buys := []BuyOrder{{ID: 1, Amount: 100_000_00}} // 100,000 EGP
	ref := PerShare(1000)                           // 10 EGP a share
	plan, err := PlanBatch(buys, nil, ref, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	fill := Fill{Units: plan.BrokerShares * UnitsPerShare, Cost: plan.BrokerShares * 1010}
	s, err := Settle(buys, nil, plan, fill, ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s.HouseUnits < UnitsPerShare {
		t.Fatalf("expected the house to be left with whole shares, got %d units", s.HouseUnits)
	}
	plan, err = PlanBatch(buys, nil, ref, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	fill = Fill{Units: plan.BrokerShares * UnitsPerShare, Cost: plan.BrokerShares * 1010}
	s, err = Settle(buys, nil, plan, fill, ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s.HouseUnits >= UnitsPerShare {
		t.Fatalf("with a 1%% margin the house should keep less than a share, got %d", s.HouseUnits)
	}
}

// At an unchanged price the margin costs the buyer nothing but a refund:
// fewer units, the difference comes back as cash.
func TestMarginAtUnchangedPriceRefundsBuyers(t *testing.T) {
	buys := []BuyOrder{{ID: 1, Amount: 100_000_00}}
	ref := PerShare(1000)
	plan, err := PlanBatch(buys, nil, ref, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	fill := Fill{Units: plan.BrokerShares * UnitsPerShare, Cost: plan.BrokerShares * ref.Cost}
	s, err := Settle(buys, nil, plan, fill, ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	o := s.Orders[0]
	if o.Cash+o.Refund != buys[0].Amount || o.Cash > buys[0].Amount {
		t.Fatalf("buyer paid %d refund %d of %d", o.Cash, o.Refund, buys[0].Amount)
	}
	if s.HouseUnits < 0 || s.HouseUnits >= UnitsPerShare {
		t.Fatalf("house units %d", s.HouseUnits)
	}
}

func TestMarginOutOfRangeIsRefused(t *testing.T) {
	buys := []BuyOrder{{ID: 1, Amount: 1000}}
	for _, m := range []int64{-1, 2001, math.MaxInt64, math.MinInt64} {
		if _, err := PlanBatch(buys, nil, PerShare(1000), 0, m); !errors.Is(err, ErrInvalidMargin) {
			t.Fatalf("margin %d: got %v, want ErrInvalidMargin", m, err)
		}
	}
	for _, m := range []int64{0, 100, 2000} {
		if _, err := PlanBatch(buys, nil, PerShare(1000), 0, m); err != nil {
			t.Fatalf("margin %d refused: %v", m, err)
		}
	}
}

func TestMarginOnHugePriceIsAnOverflowError(t *testing.T) {
	buys := []BuyOrder{{ID: 1, Amount: 1000}}
	if _, err := PlanBatch(buys, nil, Price{Cost: math.MaxInt64 / 2, Units: UnitsPerShare}, 0, 100); !errors.Is(err, ErrOverflow) {
		t.Fatalf("got %v, want ErrOverflow", err)
	}
}

// Review gap 1: unit sums that wrap around int64 must be an error, never a
// silently wrong plan.
func TestPlanSumsOverflowIsAnError(t *testing.T) {
	ref := PerShare(1)
	big := int64(9_000_000_000_000) // each buy fits (9e18 units), two do not
	buys := []BuyOrder{{ID: 1, Amount: big}, {ID: 2, Amount: big}}
	if _, err := PlanBatch(buys, nil, ref, 0, 0); !errors.Is(err, ErrOverflow) {
		t.Fatalf("buy sum: got %v, want ErrOverflow", err)
	}
	sells := []SellOrder{{ID: 1, Qty: math.MaxInt64}, {ID: 2, Qty: 1}}
	if _, err := PlanBatch(nil, sells, ref, 0, 0); !errors.Is(err, ErrOverflow) {
		t.Fatalf("sell sum: got %v, want ErrOverflow", err)
	}
}

func TestPlanRejectsNegativeInputs(t *testing.T) {
	ref := PerShare(1000)
	if _, err := PlanBatch(nil, []SellOrder{{ID: 4, Qty: -5}}, ref, 0, 0); !errors.Is(err, ErrNegative) {
		t.Fatalf("negative sell: got %v", err)
	}
	if _, err := PlanBatch([]BuyOrder{{ID: 4, Amount: -5}}, nil, ref, 0, 0); !errors.Is(err, ErrNegative) {
		t.Fatalf("negative buy: got %v", err)
	}
	if _, err := PlanBatch(nil, nil, ref, -1, 0); !errors.Is(err, ErrNegative) {
		t.Fatalf("negative house: got %v", err)
	}
}

// Review gap 2: BrokerShares * UnitsPerShare must not wrap.
func TestSettleBrokerSharesTimesUnitsOverflow(t *testing.T) {
	plan := Plan{BrokerSide: Buy, BrokerShares: math.MaxInt64/UnitsPerShare + 1}
	buys := []BuyOrder{{ID: 1, Amount: 1000}}
	if _, err := Settle(buys, nil, plan, Fill{}, PerShare(1000), 0); !errors.Is(err, ErrOverflow) {
		t.Fatalf("got %v, want ErrOverflow", err)
	}
}

// Review gap 3: a broker report or house balance that is negative is a bug
// upstream. Settle must refuse it instead of settling on bad numbers.
func TestSettleRejectsNegativeInputs(t *testing.T) {
	ref := PerShare(1000)
	buys := []BuyOrder{{ID: 1, Amount: 100_000}}
	plan, err := PlanBatch(buys, nil, ref, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	good := Fill{Units: plan.BrokerShares * UnitsPerShare, Cost: plan.BrokerShares * 1000}
	cases := map[string]struct {
		fill  Fill
		house int64
	}{
		"negative fill units": {Fill{Units: -good.Units, Cost: good.Cost}, 0},
		"negative fill cost":  {Fill{Units: good.Units, Cost: -good.Cost}, 0},
		"negative house":      {good, -1},
	}
	for name, c := range cases {
		if _, err := Settle(buys, nil, plan, c.fill, ref, c.house); !errors.Is(err, ErrNegative) {
			t.Errorf("%s: got %v, want ErrNegative", name, err)
		}
	}
	if _, err := Settle(nil, []SellOrder{{ID: 9, Qty: -1}}, Plan{}, Fill{}, ref, 0); !errors.Is(err, ErrNegative) {
		t.Errorf("negative sell qty: got %v, want ErrNegative", err)
	}
}

// Review gap 4: an error names the order that caused it.
func TestSettleErrorNamesTheOrder(t *testing.T) {
	_, err := Settle([]BuyOrder{{ID: 77, Amount: -1}}, nil, Plan{}, Fill{}, PerShare(1000), 0)
	if !errors.Is(err, ErrNegative) || !strings.Contains(err.Error(), "77") {
		t.Fatalf("got %v, want ErrNegative naming order 77", err)
	}
	_, err = Settle(nil, []SellOrder{{ID: 88, Qty: -1}}, Plan{}, Fill{}, PerShare(1000), 0)
	if !errors.Is(err, ErrNegative) || !strings.Contains(err.Error(), "88") {
		t.Fatalf("got %v, want ErrNegative naming order 88", err)
	}
}

// Review loop 1: money without units is not a fill. Settle used to accept it
// and move cash between the house and the broker for nothing.
func TestSettleRefusesMoneyWithoutUnits(t *testing.T) {
	buys := []BuyOrder{{ID: 1, Amount: 100_000}}
	plan, err := PlanBatch(buys, nil, PerShare(1000), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Settle(buys, nil, plan, Fill{Units: 0, Cost: 500}, PerShare(1000), 0); !errors.Is(err, ErrInvalidFill) {
		t.Fatalf("got %v, want ErrInvalidFill", err)
	}
}

// Review loop 1: a side that is not buy, sell or empty must not fall into the
// "buy" branch by accident.
func TestSettleRefusesUnknownBrokerSide(t *testing.T) {
	buys := []BuyOrder{{ID: 1, Amount: 100_000}}
	plan := Plan{BrokerSide: "hold", BrokerShares: 1}
	if _, err := Settle(buys, nil, plan, Fill{}, PerShare(1000), 0); !errors.Is(err, ErrInvalidFill) {
		t.Fatalf("got %v, want ErrInvalidFill", err)
	}
}
