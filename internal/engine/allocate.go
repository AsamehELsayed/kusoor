package engine

import (
	"math/big"
	"sort"
)

// Allocate splits `units` across requests in proportion to their size using the
// largest-remainder method. Requests are ordered oldest first; on equal
// remainders the older request gets the extra unit. The result never gives a
// request more than it asked for, and sums to min(units, sum(req)).
func Allocate(units int64, req []int64) []int64 {
	out := make([]int64, len(req))
	var total int64
	for _, r := range req {
		total += r
	}
	if units <= 0 || total == 0 {
		return out
	}
	if units >= total {
		copy(out, req)
		return out
	}
	rem := make([]*big.Int, len(req))
	var used int64
	for i, r := range req {
		q, m := new(big.Int).QuoRem(mul(units, r), big.NewInt(total), new(big.Int))
		out[i] = q.Int64()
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
	return out
}
