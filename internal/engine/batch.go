package engine

import (
	"errors"
	"fmt"
	"math"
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

// ErrInvalidFill: the broker report or the plan it answers does not make sense.
var ErrInvalidFill = errors.New("engine: invalid fill")

// ErrInvalidMargin: the safety margin is outside 0..MaxMarginBps.
var ErrInvalidMargin = errors.New("engine: invalid safety margin")

// MaxMarginBps is the largest safety margin the engine accepts: 20%.
const MaxMarginBps int64 = 2_000

// checked adds and subtracts int64 values and remembers the first overflow.
// A sum that wraps around could look like a valid amount, so every total in
// this file goes through it.
type checked struct{ err error }

func (c *checked) add(a, b int64) int64 {
	if c.err != nil {
		return 0
	}
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		c.err = ErrOverflow
		return 0
	}
	return a + b
}

func (c *checked) sub(a, b int64) int64 {
	if b == math.MinInt64 {
		c.err = ErrOverflow
		return 0
	}
	return c.add(a, -b)
}

func (c *checked) mul(a, b int64) int64 {
	if c.err != nil {
		return 0
	}
	v, err := toInt64(mul(a, b))
	if err != nil {
		c.err = err
		return 0
	}
	return v
}

// WithMargin raises a price by marginBps basis points (100 = 1%).
func WithMargin(p Price, marginBps int64) (Price, error) {
	if err := p.valid(); err != nil {
		return Price{}, err
	}
	if marginBps < 0 || marginBps > MaxMarginBps {
		return Price{}, fmt.Errorf("%w: %d bps, allowed 0..%d", ErrInvalidMargin, marginBps, MaxMarginBps)
	}
	var c checked
	out := Price{Cost: c.mul(p.Cost, 10_000+marginBps), Units: c.mul(p.Units, 10_000)}
	return out, c.err
}

// PlanBatch nets buyers against sellers and decides the whole-share order for
// the broker. Buyers are estimated at the reference price plus a safety
// margin, so if the broker fills up to marginBps higher, the batch has not
// over-bought and the house is not left holding extra shares. The cost of the
// margin: at an unchanged price buyers get slightly fewer units and the rest
// of their money comes back. The house inventory is used before buying more.
func PlanBatch(buys []BuyOrder, sells []SellOrder, ref Price, houseUnits, marginBps int64) (Plan, error) {
	est, err := WithMargin(ref, marginBps)
	if err != nil {
		return Plan{}, err
	}
	if houseUnits < 0 {
		return Plan{}, fmt.Errorf("%w: house units %d", ErrNegative, houseUnits)
	}
	var p Plan
	var c checked
	for _, b := range buys {
		q, err := QtyForAmount(b.Amount, est)
		if err != nil {
			return Plan{}, fmt.Errorf("engine: buy order %d: %w", b.ID, err)
		}
		p.BuyUnits = c.add(p.BuyUnits, q)
	}
	for _, s := range sells {
		if s.Qty < 0 {
			return Plan{}, fmt.Errorf("engine: sell order %d: %w: quantity %d", s.ID, ErrNegative, s.Qty)
		}
		p.SellUnits = c.add(p.SellUnits, s.Qty)
	}
	net := c.sub(p.BuyUnits, p.SellUnits)
	if c.err != nil {
		return Plan{}, fmt.Errorf("engine: batch totals: %w", c.err)
	}
	switch {
	case net > 0:
		if need := net - houseUnits; need > 0 {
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
// Every total is overflow-checked, and negative inputs are refused: a negative
// broker report or house balance is a bug upstream, not something to settle on.
func Settle(buys []BuyOrder, sells []SellOrder, plan Plan, fill Fill, ref Price, houseUnits int64) (Settlement, error) {
	if fill.Units < 0 || fill.Cost < 0 {
		return Settlement{}, fmt.Errorf("%w: broker fill %d units for %d", ErrNegative, fill.Units, fill.Cost)
	}
	if houseUnits < 0 {
		return Settlement{}, fmt.Errorf("%w: house units %d", ErrNegative, houseUnits)
	}
	if plan.BrokerShares < 0 {
		return Settlement{}, fmt.Errorf("%w: broker shares %d", ErrNegative, plan.BrokerShares)
	}
	var c checked
	planned := c.mul(plan.BrokerShares, UnitsPerShare)
	if c.err != nil {
		return Settlement{}, fmt.Errorf("engine: broker shares %d: %w", plan.BrokerShares, c.err)
	}
	price := ref
	if fill.Units > 0 {
		price = Price{Cost: fill.Cost, Units: fill.Units}
	}
	if err := price.valid(); err != nil {
		return Settlement{}, err
	}
	if plan.BrokerSide != "" && plan.BrokerSide != Buy && plan.BrokerSide != Sell {
		return Settlement{}, fmt.Errorf("%w: broker side %q", ErrInvalidFill, plan.BrokerSide)
	}
	if plan.BrokerSide == "" && fill.Units != 0 {
		return Settlement{}, fmt.Errorf("%w: fill without a broker order", ErrInvalidFill)
	}
	if fill.Units == 0 && fill.Cost != 0 {
		return Settlement{}, fmt.Errorf("%w: %d piastres for no units", ErrInvalidFill, fill.Cost)
	}
	if fill.Units > planned {
		return Settlement{}, fmt.Errorf("%w: broker filled more than ordered", ErrInvalidFill)
	}

	want := make([]int64, len(buys))
	for i, b := range buys {
		q, err := QtyForAmount(b.Amount, price)
		if err != nil {
			return Settlement{}, fmt.Errorf("engine: buy order %d: %w", b.ID, err)
		}
		want[i] = q
	}
	offer := make([]int64, len(sells))
	var offerTotal int64
	for i, s := range sells {
		if s.Qty < 0 {
			return Settlement{}, fmt.Errorf("engine: sell order %d: %w: quantity %d", s.ID, ErrNegative, s.Qty)
		}
		offer[i] = s.Qty
		offerTotal = c.add(offerTotal, s.Qty)
	}

	s := Settlement{Price: price}
	var got, sold []int64
	var err error
	switch plan.BrokerSide {
	case Sell:
		// Sellers are the bigger side. Their units go to buyers, the broker,
		// and the house takes the fractional rest (less than one share).
		// If the broker's price came in lower than planned, buyers want more
		// units than planned. They can only get what sellers and the house
		// can supply after the broker's share.
		avail := c.add(c.sub(offerTotal, fill.Units), houseUnits)
		if c.err != nil {
			return Settlement{}, fmt.Errorf("engine: supply: %w", c.err)
		}
		if got, err = Allocate(max(0, avail), want); err != nil {
			return Settlement{}, err
		}
		var gotSum int64
		for _, g := range got {
			gotSum = c.add(gotSum, g)
		}
		absorbable := c.add(gotSum, fill.Units)
		houseTake := max(0, c.sub(c.sub(offerTotal, gotSum), planned))
		if fill.Units == planned {
			absorbable = c.add(absorbable, houseTake)
		}
		if c.err != nil {
			return Settlement{}, fmt.Errorf("engine: supply: %w", c.err)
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
		supply := c.add(c.add(offerTotal, fill.Units), houseUnits)
		if c.err != nil {
			return Settlement{}, fmt.Errorf("engine: supply: %w", c.err)
		}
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
			return Settlement{}, fmt.Errorf("engine: buy order %d: %w", b.ID, err)
		}
		s.Orders = append(s.Orders, OrderResult{OrderID: b.ID, Side: Buy, Units: got[i], Cash: cost, Refund: c.sub(b.Amount, cost)})
		gotTotal = c.add(gotTotal, got[i])
		buyCash = c.add(buyCash, cost)
	}
	for i, o := range sells {
		cash, err := CostHalfEven(sold[i], price)
		if err != nil {
			return Settlement{}, fmt.Errorf("engine: sell order %d: %w", o.ID, err)
		}
		s.Orders = append(s.Orders, OrderResult{OrderID: o.ID, Side: Sell, Units: sold[i], Cash: cash, Refund: c.sub(o.Qty, sold[i])})
		soldTotal = c.add(soldTotal, sold[i])
		sellCash = c.add(sellCash, cash)
	}

	// Conservation: every unit and piastre that moved has a counterpart.
	s.HouseUnits = c.sub(c.add(soldTotal, s.BrokerUnits), gotTotal)
	s.HouseCash = c.add(c.sub(buyCash, sellCash), s.BrokerCash)
	if c.err != nil {
		return Settlement{}, fmt.Errorf("engine: settlement totals: %w", c.err)
	}
	if after := c.add(houseUnits, s.HouseUnits); c.err != nil {
		return Settlement{}, fmt.Errorf("engine: house inventory: %w", c.err)
	} else if after < 0 {
		return Settlement{}, ErrHouseShort
	}
	return s, nil
}
