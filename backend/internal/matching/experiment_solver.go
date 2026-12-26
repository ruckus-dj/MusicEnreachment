package matching

import (
	"context"
	"math"
	"math/big"
	"slices"
)

func solveTrial(ctx context.Context, rows []trialRow, threshold float64, budget int) ([]int, error) {
	result := make([]int, len(rows))
	for _, indices := range trialComponents(rows) {
		group := make([]trialRow, len(indices))
		for i, index := range indices {
			group[i] = rows[index]
		}

		costs := trialCosts(ctx, group, threshold)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var assignment []int
		if trialClique(group) {
			assignment = trialHungarian(ctx, costs, len(group[0].scores))
		} else {
			assignment = trialSearch(ctx, group, costs, &budget)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if assignment == nil {
			return nil, errTrialBudget
		}
		for i, index := range indices {
			result[index] = assignment[i]
		}
	}
	return result, nil
}

// Positions can be reused independently across connected components.
// Expand each folder once, then restore canonical row order.
func trialComponents(rows []trialRow) [][]int {
	members := make(map[string][]int)
	for i, row := range rows {
		for _, folder := range row.folders {
			members[folder] = append(members[folder], i)
		}
	}

	seen := make([]bool, len(rows))
	groups := [][]int{}
	for i := range rows {
		if seen[i] {
			continue
		}
		seen[i] = true
		group := []int{i}
		for head := 0; head < len(group); head++ {
			for _, folder := range rows[group[head]].folders {
				for _, j := range members[folder] {
					if !seen[j] {
						seen[j] = true
						group = append(group, j)
					}
				}
				delete(members, folder)
			}
		}
		slices.Sort(group)
		groups = append(groups, group)
	}
	return groups
}

// Pairwise conflicts suffice for ordinary assignment even when no
// single folder is shared by the entire component.
func trialClique(rows []trialRow) bool {
	for i, row := range rows {
		for _, other := range rows[:i] {
			if !trialOverlap(row.folders, other.folders) {
				return false
			}
		}
	}
	return true
}

func trialOverlap(a, b []string) bool {
	for len(a) > 0 && len(b) > 0 {
		switch {
		case a[0] == b[0]:
			return true
		case a[0] < b[0]:
			a = a[1:]
		default:
			b = b[1:]
		}
	}
	return false
}

type trialEdge struct {
	column int
	cost   big.Int
}

// Minimize the negated tuple (exact surplus, count, reverse column ranks).
// Each row contributes one digit in base m+1, with zero for a free row.
// The entire digit string fits below one count unit, and all n counts
// together with the digits fit below one unit of scaled surplus.
func trialCosts(ctx context.Context, rows []trialRow, threshold float64) [][]trialEdge {
	n, m := len(rows), len(rows[0].scores)
	base := big.NewInt(int64(m + 1))
	count := new(big.Int).Exp(base, big.NewInt(int64(n)), nil)
	unit := new(big.Int).Mul(count, big.NewInt(int64(n+1)))
	place := new(big.Int).Set(count)

	// A binary64 significand has at most 53 bits. Scale both operands
	// before subtraction so even cancellation and subnormals are exact.
	_, exponent := math.Frexp(threshold)
	for _, row := range rows {
		for _, score := range row.scores {
			_, e := math.Frexp(score.Value)
			exponent = min(exponent, e)
		}
	}
	scaled := func(value float64) *big.Int {
		f := big.NewFloat(value)
		f.SetMantExp(f, 53-exponent)
		z, _ := f.Int(nil)
		return z
	}
	floor := scaled(threshold)
	costs := make([][]trialEdge, n)
	for i, row := range rows {
		if ctx.Err() != nil {
			return nil
		}
		place.Quo(place, base)
		for j, score := range row.scores {
			if score.Weight == 0 || score.Value < threshold {
				continue
			}
			value := scaled(score.Value)
			value.Sub(value, floor).Mul(value, unit).Add(value, count)
			digit := new(big.Int).Mul(place, big.NewInt(int64(m-j)))
			value.Add(value, digit)
			edge := trialEdge{column: j}
			edge.cost.Neg(value)
			costs[i] = append(costs[i], edge)
		}
		// A private dummy column makes every partial assignment feasible.
		costs[i] = append(costs[i], trialEdge{column: m + i})
	}
	return costs
}

// Rectangular Hungarian algorithm. Column zero is the augmenting path
// root, and owner[j] is the one-based row matched to column j.
func trialHungarian(ctx context.Context, costs [][]trialEdge, m int) []int {
	n := len(costs)
	width := m + n + 1
	owner := make([]int, width)
	prev := make([]int, width)
	u := make([]big.Int, n+1)
	v := make([]big.Int, width)
	slack := make([]big.Int, width)
	reached := make([]bool, width)
	used := make([]bool, width)
	var reduced, delta big.Int
	for i := range costs {
		clear(used)
		clear(reached)
		owner[0] = i + 1
		var j int
		for owner[j] != 0 {
			if ctx.Err() != nil {
				return nil
			}
			used[j] = true
			r := owner[j]
			for _, edge := range costs[r-1] {
				k := edge.column + 1
				if used[k] {
					continue
				}
				reduced.Sub(&edge.cost, &u[r]).Sub(&reduced, &v[k])
				if !reached[k] || reduced.Cmp(&slack[k]) < 0 {
					slack[k].Set(&reduced)
					reached[k] = true
					prev[k] = j
				}
			}

			// Earlier rows in the tree may reach columns absent from r.
			var next int
			for k := range width {
				if used[k] || !reached[k] {
					continue
				}
				if next == 0 || slack[k].Cmp(&slack[next]) < 0 {
					next = k
				}
			}
			delta.Set(&slack[next])
			for k, row := range owner {
				if used[k] {
					u[row].Add(&u[row], &delta)
					v[k].Sub(&v[k], &delta)
				} else if reached[k] {
					slack[k].Sub(&slack[k], &delta)
				}
			}
			j = next
		}
		for j != 0 {
			owner[j] = owner[prev[j]]
			j = prev[j]
		}
	}

	result := make([]int, n)
	for j, row := range owner[1:] {
		if row != 0 {
			result[row-1] = trialColumnIndex(j, m)
		}
	}
	return result
}

func trialColumnIndex(column, m int) int {
	if column >= m {
		return -1
	}
	return column
}

// Iterative branch and bound. Charge the root and each feasible child
// against the shared budget. A partial optimum never escapes on exhaustion.
func trialSearch(ctx context.Context, rows []trialRow, costs [][]trialEdge, budget *int) []int {
	n, m := len(rows), len(rows[0].scores)
	conflicts := make([][]int, n)
	suffix := make([]big.Int, n+1)
	for i := n - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return nil
		}
		for j := range i {
			if trialOverlap(rows[i].folders, rows[j].folders) {
				conflicts[i] = append(conflicts[i], j)
			}
		}
		slices.SortFunc(costs[i], func(a, b trialEdge) int { return a.cost.Cmp(&b.cost) })
		suffix[i].Add(&suffix[i+1], &costs[i][0].cost)
	}

	if *budget <= 0 {
		return nil
	}
	*budget--
	best := make([]int, n)
	for i := range best {
		best[i] = -1
	}
	var optimum, bound big.Int
	path := make([]int, n)
	next := make([]int, n)
	prefix := make([]big.Int, n+1)
	for depth := 0; depth >= 0; {
		if ctx.Err() != nil {
			return nil
		}
		if next[depth] == len(costs[depth]) {
			next[depth] = 0
			depth--
			continue
		}
		edge := &costs[depth][next[depth]]
		next[depth]++
		prefix[depth+1].Add(&prefix[depth], &edge.cost)
		bound.Add(&prefix[depth+1], &suffix[depth+1])
		if bound.Cmp(&optimum) >= 0 {
			// Remaining siblings cannot improve even without conflicts.
			next[depth] = len(costs[depth])
			continue
		}
		if slices.ContainsFunc(conflicts[depth], func(j int) bool {
			return path[j] == edge.column
		}) {
			continue
		}
		if *budget <= 0 {
			return nil
		}
		*budget--
		path[depth] = trialColumnIndex(edge.column, m)
		if depth+1 == n {
			optimum.Set(&prefix[n])
			copy(best, path)
			continue
		}
		depth++
	}
	return best
}
