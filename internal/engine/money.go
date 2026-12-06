package engine

import (
	"fmt"
	"math/big"
)

// UnitsPerShare is a design choice: one share is split into one million units.
const UnitsPerShare int64 = 1_000_000

// Price is the batch price as an exact ratio: Cost piastres buy Units units.
// Keeping the ratio (instead of a rounded per-unit price) means every order in
// the batch is priced from the same exact numbers.
type Price struct {
	Cost  int64 // piastres
	Units int64 // units bought or sold for Cost
}

// PerShare builds a price from a whole-share price in piastres.
func PerShare(piastres int64) Price { return Price{Cost: piastres, Units: UnitsPerShare} }

func (p Price) valid() error {
	if p.Cost <= 0 || p.Units <= 0 {
		return fmt.Errorf("engine: invalid price %d/%d", p.Cost, p.Units)
	}
	return nil
}

func mul(a, b int64) *big.Int { return new(big.Int).Mul(big.NewInt(a), big.NewInt(b)) }

func toInt64(x *big.Int) int64 {
	if !x.IsInt64() {
		panic(fmt.Sprintf("engine: %s does not fit in int64", x))
	}
	return x.Int64()
}

// QtyForAmount is how many units an amount of piastres buys at price p.
// It rounds down, so a buyer never gets units they did not pay for.
func QtyForAmount(amount int64, p Price) int64 {
	n := mul(amount, p.Units)
	return toInt64(n.Quo(n, big.NewInt(p.Cost)))
}

// CostHalfEven is the piastre cost of qty units at price p, rounded to the
// nearest piastre with ties going to the even piastre (banker's rounding).
func CostHalfEven(qty int64, p Price) int64 {
	n := mul(qty, p.Cost)
	d := big.NewInt(p.Units)
	q, r := new(big.Int).QuoRem(n, d, new(big.Int))
	c := r.Lsh(r, 1).Cmp(d)
	if c > 0 || (c == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(1))
	}
	return toInt64(q)
}

// ceilDiv is ceil(a/b) for a >= 0, b > 0.
func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }
