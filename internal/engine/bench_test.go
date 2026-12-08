package engine

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// Benchmarks of the pure batch math for batch sizes the simulation uses.
// They need no database, so they measure the engine alone.

func benchOrders(n int) ([]BuyOrder, []SellOrder) {
	rng := rand.New(rand.NewPCG(1, 2))
	var buys []BuyOrder
	var sells []SellOrder
	for i := range n {
		if i%4 == 3 {
			sells = append(sells, SellOrder{ID: int64(i), Qty: 1 + rng.Int64N(5*UnitsPerShare)})
		} else {
			buys = append(buys, BuyOrder{ID: int64(i), Amount: 10_00 + rng.Int64N(500_00)})
		}
	}
	return buys, sells
}

func BenchmarkPlanAndSettle(b *testing.B) {
	for _, n := range []int{100, 1_000, 10_000} {
		buys, sells := benchOrders(n)
		ref := PerShare(8015)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				plan, err := PlanBatch(buys, sells, ref, 50*UnitsPerShare, 100)
				if err != nil {
					b.Fatal(err)
				}
				fill := Fill{}
				if plan.BrokerShares > 0 {
					fill = Fill{Units: plan.BrokerShares * UnitsPerShare, Cost: plan.BrokerShares * 8015}
				}
				if _, err := Settle(buys, sells, plan, fill, ref, 50*UnitsPerShare); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkAllocate(b *testing.B) {
	for _, n := range []int{100, 10_000} {
		rng := rand.New(rand.NewPCG(3, 4))
		req := make([]int64, n)
		var total int64
		for i := range req {
			req[i] = 1 + rng.Int64N(3*UnitsPerShare)
			total += req[i]
		}
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				if _, err := Allocate(total/2, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
