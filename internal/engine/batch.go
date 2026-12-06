package engine

import (
	"errors"
	"fmt"
)

// Side of an order or of the broker order.
type Side string

const (
	Buy  Side = "buy"
	Sell Side = "sell"
)

// BuyOrder spends an amount of piastres. SellOrder sells a quantity of units.
// Orders in a slice are oldest first; that order breaks ties in Allocate.
type BuyOrder struct {
	ID     int64
	Amount int64 // piastres reserved for this order
}

type SellOrder struct {
	ID  int64
	Qty int64 // units reserved for this order
}

// Plan is what the batch sends to the broker after internal netting.
type Plan struct {
	BuyUnits     int64 // estimated units buyers want at the reference price
	SellUnits    int64 // units sellers offer
	BrokerSide   Side  // empty when nothing goes to the broker
	BrokerShares int64 // whole shares only
}

// PlanBatch nets buyers against sellers at a reference price and decides the
// whole-share order for the broker. The house inventory (units the house
// already holds) is used before buying more from the broker.
func PlanBatch(buys []BuyOrder, sells []SellOrder, ref Price, houseUnits int64) (Plan, error) {
	if err := ref.valid(); err != nil {
		return Plan{}, err
	}
	var p Plan
	for _, b := range buys {
		q, err := QtyForAmount(b.Amount, ref)
		if err != nil {
			return Plan{}, fmt.Errorf("engine: buy order %d: %w", b.ID, err)
		}
		p.BuyUnits += q
	}
	for _, s := range sells {
		p.SellUnits += s.Qty
	}
	net := p.BuyUnits - p.SellUnits
	switch {
	case net > 0:
		need := net - houseUnits
		if need > 0 {
			p.BrokerSide, p.BrokerShares = Buy, ceilDiv(need, UnitsPerShare)
		}
	case net < 0:
		if whole := -net / UnitsPerShare; whole > 0 {
			p.BrokerSide, p.BrokerShares = Sell, whole
		}
	}
	return p, nil
}

// Fill is what the broker actually did for the batch's broker order.
type Fill struct {
	Units int64 // units filled (whole shares * UnitsPerShare, may be partial)
	Cost  int64 // total piastres for those units
}

// OrderResult is one customer's outcome. For a buy, Cash is what they pay and
// Refund is the unused part of their reservation. For a sell, Cash is what
// they receive and Unfilled units go back to them.
type OrderResult struct {
	OrderID int64
	Side    Side
	Units   int64
	Cash    int64
	Refund  int64 // buy: unused piastres; sell: unfilled units
}

// Settlement is the full outcome of a batch. House* are the house account's
// changes, Broker* are the broker side's changes (outside world).
type Settlement struct {
	Price       Price
	Orders      []OrderResult
	HouseUnits  int64 // + house gains units, - house gives units
	HouseCash   int64 // + house gains piastres
	BrokerUnits int64 // + units we received from the broker, - units we delivered
	BrokerCash  int64 // + piastres we received from the broker, - piastres we paid
}

var ErrHouseShort = errors.New("engine: house inventory is not enough")

// Settle prices every order at the same batch price and decides who gets what.
// If the broker traded, the batch price is the broker's average price
// (fill.Cost / fill.Units). Otherwise the reference price is used.
func Settle(buys []BuyOrder, sells []SellOrder, plan Plan, fill Fill, ref Price, houseUnits int64) (Settlement, error) {
	price := ref
	if fill.Units > 0 {
		price = Price{Cost: fill.Cost, Units: fill.Units}
	}
	if err := price.valid(); err != nil {
		return Settlement{}, err
	}
	if plan.BrokerSide == "" && fill.Units != 0 {
		return Settlement{}, fmt.Errorf("engine: fill without a broker order")
	}
	if fill.Units > plan.BrokerShares*UnitsPerShare {
		return Settlement{}, fmt.Errorf("engine: broker filled more than ordered")
	}

	want := make([]int64, len(buys))
	var wantTotal int64
	for i, b := range buys {
		q, err := QtyForAmount(b.Amount, price)
		if err != nil {
			return Settlement{}, fmt.Errorf("engine: buy order %d: %w", b.ID, err)
		}
		want[i] = q
		wantTotal += want[i]
	}
	offer := make([]int64, len(sells))
	var offerTotal int64
	for i, s := range sells {
		offer[i] = s.Qty
		offerTotal += s.Qty
	}

	s := Settlement{Price: price}
	var got, sold []int64
	switch plan.BrokerSide {
	case Sell:
		// Sellers are the bigger side. Their units go to buyers, the broker,
		// and the house takes the fractional rest (less than one share).
		// If the broker's price came in lower than planned, buyers want more
		// units than planned. They can only get what sellers and the house
		// can supply after the broker's share.
		var err error
		if got, err = Allocate(max(0, offerTotal-fill.Units+houseUnits), want); err != nil {
			return Settlement{}, err
		}
		var gotSum int64
		for _, g := range got {
			gotSum += g
		}
		absorbable := gotSum + fill.Units
		planned := plan.BrokerShares * UnitsPerShare
		houseTake := offerTotal - gotSum - planned
		if houseTake < 0 {
			houseTake = 0
		}
		if fill.Units == planned {
			absorbable += houseTake
		}
		if sold, err = Allocate(absorbable, offer); err != nil {
			return Settlement{}, err
		}
		s.BrokerUnits = -fill.Units
		s.BrokerCash = fill.Cost
	default:
		// Buyers are the bigger side (or the sides cross exactly). Supply is
		// sellers + broker fill + whatever the house can give.
		sold = offer
		supply := offerTotal + fill.Units + houseUnits
		var err error
		if got, err = Allocate(supply, want); err != nil {
			return Settlement{}, err
		}
		if plan.BrokerSide == Buy {
			s.BrokerUnits = fill.Units
			s.BrokerCash = -fill.Cost
		}
	}

	var gotTotal, soldTotal, buyCash, sellCash int64
	for i, b := range buys {
		cost, err := CostHalfEven(got[i], price)
		if err != nil {
			return Settlement{}, err
		}
		s.Orders = append(s.Orders, OrderResult{OrderID: b.ID, Side: Buy, Units: got[i], Cash: cost, Refund: b.Amount - cost})
		gotTotal += got[i]
		buyCash += cost
	}
	for i, o := range sells {
		cash, err := CostHalfEven(sold[i], price)
		if err != nil {
			return Settlement{}, err
		}
		s.Orders = append(s.Orders, OrderResult{OrderID: o.ID, Side: Sell, Units: sold[i], Cash: cash, Refund: o.Qty - sold[i]})
		soldTotal += sold[i]
		sellCash += cash
	}

	// Conservation: every unit and piastre that moved has a counterpart.
	s.HouseUnits = soldTotal + s.BrokerUnits - gotTotal
	s.HouseCash = buyCash - sellCash + s.BrokerCash
	if houseUnits+s.HouseUnits < 0 {
		return Settlement{}, ErrHouseShort
	}
	return s, nil
}
