package engine

import (
	"fmt"
	"math/big"
	"sort"
)

// Allocate splits `units` across requests in proportion to their size using the
// largest-remainder method. Requests are ordered oldest first; on equal
// remainders the older request gets the extra unit. The result never gives a
// request more than it asked for, and sums to min(units, sum(req)).
// It returns an error for negative inputs or a request total that does not fit
// in int64. The input slice is not modified.
func Allocate(units int64, req []int64) ([]int64, error) {
	if units < 0 {
		return nil, fmt.Errorf("%w: units %d", ErrNegative, units)
	}
	total := new(big.Int)
	for i, r := range req {
		if r < 0 {
			return nil, fmt.Errorf("%w: request %d is %d", ErrNegative, i, r)
		}
		total.Add(total, big.NewInt(r))
	}
	if !total.IsInt64() {
		return nil, fmt.Errorf("%w: requests total %s", ErrOverflow, total)
	}
	sum := total.Int64()
	out := make([]int64, len(req))
	if units == 0 || sum == 0 {
		return out, nil
	}
	if units >= sum {
		copy(out, req)
		return out, nil
	}
	rem := make([]*big.Int, len(req))
	var used int64
	for i, r := range req {
		q, m := new(big.Int).QuoRem(mul(units, r), total, new(big.Int))
		out[i] = q.Int64() // q <= r, so it fits
		rem[i] = m
		used += out[i]
	}
	idx := make([]int, len(req))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return rem[idx[a]].Cmp(rem[idx[b]]) > 0 })
	for k := int64(0); k < units-used; k++ {
		out[idx[k]]++
	}
	return out, nil
}
