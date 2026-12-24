package finance_test

import (
	"errors"
	"math"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/finance"
)

func TestCoverageUsesExactMinorUnits(t *testing.T) {
	for _, tc := range []struct {
		name            string
		income, expense int64
		status          finance.CoverageStatus
		percent         uint8
		deficit         int64
		known           bool
	}{
		{"below boundary", 999_600, 1_000_000, finance.Underfunded, 99, 400, true},
		{"exact", 1_000_000, 1_000_000, finance.Covered, 100, 0, true},
		{"surplus", 1_200_000, 1_000_000, finance.Covered, 100, 0, true},
		{"no expenses", 1, 0, finance.NoExpenses, 0, 0, false},
		{"explicit zeroes", 0, 0, finance.NoExpenses, 0, 0, false},
		{"zero income", 0, 99, finance.Underfunded, 0, 99, true},
		{"floor", 1, 3, finance.Underfunded, 33, 2, true},
		{"overflow-sized numerator", math.MaxInt64 - 1, math.MaxInt64, finance.Underfunded, 99, 1, true},
		{"overflow-sized deficit", 0, math.MaxInt64, finance.Underfunded, 0, math.MaxInt64, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metric, err := finance.MeasureCoverage(finance.KnownMinor(tc.income), finance.KnownMinor(tc.expense))
			if err != nil {
				t.Fatal(err)
			}
			percent, known := metric.Percent()
			if metric.Status() != tc.status || metric.DeficitMinor() != tc.deficit || percent != tc.percent || known != tc.known {
				t.Fatalf("got status=%v percent=(%d, %t) deficit=%d", metric.Status(), percent, known, metric.DeficitMinor())
			}
		})
	}
}

func TestCoverageRejectsMissingAndNegativeTotals(t *testing.T) {
	for _, tc := range []struct {
		income, expense finance.Minor
		want            error
	}{
		{finance.Minor{}, finance.KnownMinor(0), finance.ErrIncomplete},
		{finance.KnownMinor(0), finance.Minor{}, finance.ErrIncomplete},
		{finance.KnownMinor(-1), finance.KnownMinor(0), finance.ErrNegativeTotal},
		{finance.Minor{}, finance.KnownMinor(-1), finance.ErrNegativeTotal},
	} {
		if _, err := finance.MeasureCoverage(tc.income, tc.expense); !errors.Is(err, tc.want) {
			t.Fatalf("want %v, got %v", tc.want, err)
		}
	}
}
