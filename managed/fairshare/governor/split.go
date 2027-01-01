package governor

import (
	"math/big"
	"sort"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
)

// Key names one user protocol cell of a scope.
type Key struct {
	Subscription string
	Protocol     f.Protocol
}

// Limit is a cap: Unshaped releases it (Bps must then be zero); otherwise Bps
// is the exact rate, where zero is a hard block.
type Limit struct {
	Unshaped bool
	Bps      f.Amount
}

// Cell is the limit of one Key.
type Cell struct {
	Key   Key
	Limit Limit
}

// roster returns the unique non-technical pairs of a valid configuration,
// ordered by subscription, then protocol string.
func roster(cfg f.DirectionConfig) []Key {
	seen := map[Key]bool{}
	var out []Key
	for _, b := range cfg.Bindings {
		k := Key{b.Subscription, b.Alias.Protocol}
		if b.Technical || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Subscription != out[j].Subscription {
			return out[i].Subscription < out[j].Subscription
		}
		return out[i].Protocol < out[j].Protocol
	})
	return out
}

func splitBig(a f.Amount) (*big.Int, error) {
	n, ok := new(big.Int).SetString(a.String(), 10)
	if !ok {
		return nil, ErrInvalid
	}
	return n, nil
}

func splitAmount(n *big.Int) (f.Amount, error) {
	return f.ParseAmount(n.String())
}

// split turns an accepted Ready policy and its exact observation into the full
// ordered roster of cells. In shaped mode each subscription's exact aggregate
// rate is shared across its protocols by integer max-min over the protocol
// demand (OfferedB+OpeningBacklogB summed over aliases), capped by that demand;
// leftover bytes/second go one each, in protocol order, to unsatisfied
// protocols. Idle subscriptions get a hard zero. Unshaped releases every cell.
func split(cfg f.DirectionConfig, policy f.Policy, obs *c.Observation) ([]Cell, error) {
	fail := func() ([]Cell, error) { return nil, ErrInvalid }
	if obs == nil {
		return fail()
	}
	keys := roster(cfg)
	cells := make([]Cell, len(keys))
	for i, k := range keys {
		cells[i] = Cell{Key: k}
	}
	bind := map[f.Alias]f.Binding{}
	subs := map[string]bool{}
	for _, b := range cfg.Bindings {
		bind[b.Alias] = b
		if !b.Technical {
			subs[b.Subscription] = true
		}
	}
	// Validate the actual read aliases for every mode, then accumulate demand.
	demand := map[Key]*big.Int{}
	for _, r := range obs.Reads {
		b, ok := bind[r.Flow.Alias]
		if !ok {
			return fail()
		}
		if b.Technical {
			continue
		}
		k := Key{b.Subscription, r.Flow.Alias.Protocol}
		if demand[k] == nil {
			demand[k] = new(big.Int)
		}
		demand[k].Add(demand[k], new(big.Int).SetUint64(r.OfferedB))
		demand[k].Add(demand[k], new(big.Int).SetUint64(r.OpeningBacklogB))
	}

	switch policy.Mode {
	case f.Unshaped:
		if len(policy.Rates) != 0 {
			return fail()
		}
		for i := range cells {
			cells[i].Limit = Limit{Unshaped: true}
		}
		return cells, nil
	case f.Shaped:
	default:
		return fail()
	}

	budget, err := splitBig(policy.BudgetBps)
	if err != nil {
		return fail()
	}
	total := new(big.Int)
	rates := map[string]*big.Int{}
	prev := ""
	for i, r := range policy.Rates {
		if !subs[r.Subscription] || (i > 0 && r.Subscription <= prev) {
			return fail()
		}
		prev = r.Subscription
		n, err := splitBig(r.BytesPerSecond)
		if err != nil {
			return fail()
		}
		rates[r.Subscription] = n
		total.Add(total, n)
	}
	if total.Cmp(budget) > 0 {
		return fail()
	}

	// cells are ordered by subscription then protocol: process each group.
	for lo := 0; lo < len(cells); {
		hi := lo
		for hi < len(cells) && cells[hi].Key.Subscription == cells[lo].Key.Subscription {
			hi++
		}
		sub := cells[lo].Key.Subscription
		sum := new(big.Int)
		var active []int
		for i := lo; i < hi; i++ {
			if d := demand[cells[i].Key]; d != nil && d.Sign() > 0 {
				sum.Add(sum, d)
				active = append(active, i)
			}
		}
		rate, has := rates[sub]
		switch {
		case len(active) == 0:
			if has {
				return fail()
			}
		case !has || rate.Cmp(sum) > 0:
			return fail()
		default:
			rem := new(big.Int).Set(rate)
			for len(active) > 0 {
				q := new(big.Int).Div(rem, big.NewInt(int64(len(active))))
				var rest []int
				for _, i := range active {
					d := demand[cells[i].Key]
					if d.Cmp(q) <= 0 {
						rem.Sub(rem, d)
						a, err := splitAmount(d)
						if err != nil {
							return fail()
						}
						cells[i].Limit.Bps = a
					} else {
						rest = append(rest, i)
					}
				}
				if len(rest) == len(active) {
					r := new(big.Int)
					q, r = new(big.Int).QuoRem(rem, big.NewInt(int64(len(rest))), r)
					for n, i := range rest {
						v := new(big.Int).Set(q)
						if big.NewInt(int64(n)).Cmp(r) < 0 {
							v.Add(v, big.NewInt(1))
						}
						a, err := splitAmount(v)
						if err != nil {
							return fail()
						}
						cells[i].Limit.Bps = a
					}
					break
				}
				active = rest
			}
		}
		lo = hi
	}
	return cells, nil
}
