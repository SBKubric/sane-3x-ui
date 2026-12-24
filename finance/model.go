// Package finance models the standalone service's manual monthly ledger.
// Its types and methods are local Go domain objects, not a wire contract.
package finance

import (
	"errors"
	"math/bits"
)

var (
	ErrIncomplete    = errors.New("both finance totals are required")
	ErrNegativeTotal = errors.New("finance income and expense must be nonnegative")
)

// Minor is an optional signed integer in the reporting currency's minor units.
// Its zero value is unknown, not an amount of zero.
type Minor struct {
	value int64
	known bool
}

func KnownMinor(value int64) Minor   { return Minor{value: value, known: true} }
func (m Minor) Value() (int64, bool) { return m.value, m.known }

func validateTotals(income, expense Minor) error {
	if income.value < 0 || expense.value < 0 {
		return ErrNegativeTotal
	}
	return nil
}

// CoverageStatus is a domain enum; only the FC adapter assigns wire values.
type CoverageStatus uint8

const (
	Underfunded CoverageStatus = iota + 1
	Covered
	NoExpenses
)

// Coverage contains only amounts and metrics safe to project. Its zero value
// is not a measurement. It deliberately has no wire serializer.
type Coverage struct {
	status  CoverageStatus
	percent uint8
	deficit int64
}

func (c Coverage) Status() CoverageStatus { return c.status }
func (c Coverage) Percent() (uint8, bool) {
	return c.percent, c.status == Underfunded || c.status == Covered
}
func (c Coverage) DeficitMinor() int64 { return c.deficit }

func MeasureCoverage(income, expense Minor) (Coverage, error) {
	if err := validateTotals(income, expense); err != nil {
		return Coverage{}, err
	}
	if !income.known || !expense.known {
		return Coverage{}, ErrIncomplete
	}
	switch {
	case expense.value == 0:
		return Coverage{status: NoExpenses}, nil
	case income.value >= expense.value:
		return Coverage{status: Covered, percent: 100}, nil
	default:
		// Use a 128-bit intermediate. Because 0 <= income < expense, the
		// quotient is below 100 and fits in a word (Div64 cannot overflow).
		hi, lo := bits.Mul64(uint64(income.value), 100)
		percent, _ := bits.Div64(hi, lo, uint64(expense.value))
		return Coverage{status: Underfunded, percent: uint8(percent), deficit: expense.value - income.value}, nil
	}
}
