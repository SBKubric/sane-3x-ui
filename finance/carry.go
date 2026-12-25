package finance

import (
	"errors"
	"math"
)

var ErrBalanceOverflow = errors.New("finance running balance exceeds signed minor-unit range")

// planCarry evaluates all affected rows before any row or audit entry changes.
// Only the next calendar month can inherit; a gap or unchanged opening stops
// propagation. An explicit opening reseeds the balance independently.
func (l *Ledger) planCarry(p AdminPeriod) ([]AdminPeriod, error) {
	date, _ := p.Month.date() // mutate has validated the month
	previous := l.periods[Month(date.AddDate(0, -1, 0).Format(monthLayout))]
	if err := calculateBalances(&p, previous.Balance); err != nil {
		return nil, err
	}
	changed := []AdminPeriod{p}
	for date = date.AddDate(0, 1, 0); ; date = date.AddDate(0, 1, 0) {
		next, ok := l.periods[Month(date.Format(monthLayout))]
		if !ok || next.Draft.OpeningBalance.known || next.EffectiveOpening == p.Balance {
			return changed, nil
		}
		if err := calculateBalances(&next, p.Balance); err != nil {
			return nil, err
		}
		changed = append(changed, next)
		p = next
	}
}

func calculateBalances(p *AdminPeriod, previousBalance Minor) error {
	p.EffectiveOpening = p.Draft.OpeningBalance
	if !p.EffectiveOpening.known {
		p.EffectiveOpening = previousBalance
	}
	p.Net, p.Balance = Minor{}, Minor{}
	if p.Draft.Income.known && p.Draft.Expense.known {
		// Both totals are nonnegative; their difference always fits int64.
		p.Net = KnownMinor(p.Draft.Income.value - p.Draft.Expense.value)
	}
	if p.Net.known && p.EffectiveOpening.known {
		opening, net := p.EffectiveOpening.value, p.Net.value
		if (net > 0 && opening > math.MaxInt64-net) || (net < 0 && opening < math.MinInt64-net) {
			return ErrBalanceOverflow
		}
		p.Balance = KnownMinor(opening + net)
	}
	return nil
}
