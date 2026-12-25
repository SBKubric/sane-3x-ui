package finance_test

import (
	"errors"
	"math"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/finance"
)

func expectBalances(t *testing.T, l *finance.Ledger, month finance.Month, opening, net, balance finance.Minor) {
	t.Helper()
	p, err := l.GetDraft(admin, month)
	if err != nil || p.EffectiveOpening != opening || p.Net != net || p.Balance != balance {
		t.Fatalf("%s: %v; opening/net/balance got %v/%v/%v, want %v/%v/%v", month, err, p.EffectiveOpening, p.Net, p.Balance, opening, net, balance)
	}
}

func TestCarryRequiresContiguousKnownBalance(t *testing.T) {
	l, _ := newLedger(t)
	k, unknown := finance.KnownMinor, finance.Minor{}
	d := totals(10, 4)
	d.OpeningBalance = k(-2)
	put(t, l, "2026-12", "dec", 0, d)
	expectBalances(t, l, "2026-12", k(-2), k(6), k(4))
	put(t, l, "2027-02", "feb", 0, totals(3, 5))
	expectBalances(t, l, "2027-02", unknown, k(-2), unknown)
	put(t, l, "2027-01", "jan", 0, totals(0, 0))
	expectBalances(t, l, "2027-01", k(4), k(0), k(4))
	expectBalances(t, l, "2027-02", k(4), k(-2), k(2))
	d = finance.Draft{Currency: "RUB", Income: k(0)}
	put(t, l, "2027-03", "mar", 0, d)
	expectBalances(t, l, "2027-03", k(2), unknown, unknown)
	put(t, l, "2027-04", "apr", 0, totals(0, 0))
	expectBalances(t, l, "2027-04", unknown, k(0), unknown)
	d = totals(4, 5)
	d.OpeningBalance = k(0)
	put(t, l, "2027-05", "may", 0, d)
	expectBalances(t, l, "2027-05", k(0), k(-1), k(-1))
	rows, err := l.ListDrafts(admin)
	if err != nil || len(rows) != 6 || rows[1].Month != "2027-01" || rows[2].Month != "2027-02" {
		t.Fatalf("admin history should contain only entered months in order: %v, %v", rows, err)
	}
}

func TestHistoricalEditAuditsCarryAndStopsAtExplicitOpening(t *testing.T) {
	l, _ := newLedger(t)
	k := finance.KnownMinor
	d := totals(0, 0)
	d.OpeningBalance = k(5)
	r := put(t, l, "2026-12", "dec", 0, d)
	jan := put(t, l, "2027-01", "jan", 0, totals(2, 0))
	d.OpeningBalance = k(10)
	put(t, l, "2027-02", "feb", 0, d)
	put(t, l, "2027-03", "mar", 0, totals(1, 0))
	d.OpeningBalance = k(6)
	edit := put(t, l, "2026-12", "dec-edit", r.Revision, d)
	expectBalances(t, l, "2027-01", k(6), k(2), k(8))
	expectBalances(t, l, "2027-02", k(10), k(0), k(10))
	expectBalances(t, l, "2027-03", k(10), k(1), k(11))
	audit, err := l.Audit(admin)
	if err != nil || len(audit) != 6 {
		t.Fatalf("audit: %v, %v", audit, err)
	}
	carry := audit[5]
	if carry.Month != "2027-01" || carry.Action != finance.CarryRecomputed || carry.PreviousRevision != jan.Revision || carry.Revision != jan.Revision+1 || carry.LedgerRevision != edit.LedgerRevision || carry.ActorID != admin.ID || carry.At != audit[4].At {
		t.Fatalf("carry audit: %+v", carry)
	}
	if _, err := l.SaveDraft(admin, "2027-01", finance.Mutation{Key: "stale-carry", ExpectedRevision: jan.Revision}, totals(0, 0)); !errors.Is(err, finance.ErrRevision) {
		t.Fatalf("derived changes must fence stale edits: %v", err)
	}
}

func TestOverflowRollsBackHistoricalEditAndCarry(t *testing.T) {
	for _, tc := range []struct {
		name            string
		start           int64
		edit            int64
		income, expense int64
	}{
		{"overflow", math.MaxInt64 - 1, math.MaxInt64, 1, 0},
		{"underflow", math.MinInt64 + 1, math.MinInt64, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := newLedger(t)
			d := totals(0, 0)
			d.OpeningBalance = finance.KnownMinor(tc.start)
			r := put(t, l, "2026-12", "dec", 0, d)
			put(t, l, "2027-01", "jan", 0, totals(tc.income, tc.expense))
			m := finance.Mutation{Key: "edit", ExpectedRevision: r.Revision}
			d.OpeningBalance = finance.KnownMinor(tc.edit)
			if _, err := l.SaveDraft(admin, "2026-12", m, d); !errors.Is(err, finance.ErrBalanceOverflow) {
				t.Fatalf("want overflow, got %v", err)
			}
			expectBalances(t, l, "2026-12", finance.KnownMinor(tc.start), finance.KnownMinor(0), finance.KnownMinor(tc.start))
			expectBalances(t, l, "2027-01", finance.KnownMinor(tc.start), finance.KnownMinor(tc.income-tc.expense), finance.KnownMinor(tc.edit))
			if audit, _ := l.Audit(admin); len(audit) != 2 {
				t.Fatalf("failed mutation appended audit: %v", audit)
			}
			d.OpeningBalance = finance.KnownMinor(tc.start)
			if r := put(t, l, "2026-12", m.Key, m.ExpectedRevision, d); r.LedgerRevision != 3 {
				t.Fatalf("failed mutation consumed revision or key: %+v", r)
			}
		})
	}
}
