package finance_test

import (
	"errors"
	"testing"
	"time"

	"github.com/coinman-dev/3ax-ui/v2/finance"
)

var (
	admin      = finance.Actor{Role: finance.Admin, ID: "synthetic-admin"}
	subscriber = finance.Actor{Role: finance.Subscriber, ID: "synthetic-subscriber"}
)

func newLedger(t *testing.T) (*finance.Ledger, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 31, 22, 30, 0, 0, time.UTC)
	l, err := finance.NewLedger("RUB", time.FixedZone("operator", 3*60*60), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return l, &now
}

func put(t *testing.T, l *finance.Ledger, month finance.Month, key string, rev uint64, draft finance.Draft) finance.Receipt {
	t.Helper()
	r, err := l.SaveDraft(admin, month, finance.Mutation{Key: key, ExpectedRevision: rev}, draft)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func totals(income, expense int64) finance.Draft {
	return finance.Draft{Currency: "RUB", Income: finance.KnownMinor(income), Expense: finance.KnownMinor(expense)}
}

func TestDraftRevisionAuditAndAdminAccess(t *testing.T) {
	l, now := newLedger(t)
	draft := finance.Draft{Currency: "RUB", Expense: finance.KnownMinor(0), AdminNote: "synthetic private note"}
	first := put(t, l, "2027-01", "create", 0, draft)
	if first.Revision != 1 || first.LedgerRevision != 1 {
		t.Fatalf("initial receipt: %+v", first)
	}
	d, err := l.GetDraft(admin, "2027-01")
	if err != nil || d.Draft != draft || d.Revision != 1 || !d.CreatedAt.Equal(*now) || !d.UpdatedAt.Equal(*now) {
		t.Fatalf("draft not preserved: %+v, %v", d, err)
	}
	if _, present := d.Draft.Income.Value(); present {
		t.Fatal("missing income became zero")
	}
	if z, present := d.Draft.Expense.Value(); !present || z != 0 {
		t.Fatal("explicit zero was lost")
	}
	for _, unauthorized := range []finance.Actor{subscriber, {}, {Role: finance.Admin}, {Role: 99, ID: "unknown-role"}} {
		if _, err := l.GetDraft(unauthorized, "2027-01"); !errors.Is(err, finance.ErrForbidden) {
			t.Fatalf("source read not forbidden: %v", err)
		}
		if _, err := l.ListDrafts(unauthorized); !errors.Is(err, finance.ErrForbidden) {
			t.Fatalf("source list not forbidden: %v", err)
		}
		if _, err := l.Audit(unauthorized); !errors.Is(err, finance.ErrForbidden) {
			t.Fatalf("audit read not forbidden: %v", err)
		}
		if _, err := l.SaveDraft(unauthorized, "2027-01", finance.Mutation{Key: "create"}, draft); !errors.Is(err, finance.ErrForbidden) {
			t.Fatalf("source write or replay not forbidden: %v", err)
		}
	}
	if _, err := l.SaveDraft(admin, "2027-01", finance.Mutation{Key: "stale"}, draft); !errors.Is(err, finance.ErrRevision) {
		t.Fatalf("stale write: %v", err)
	}
	*now = now.Add(time.Minute)
	second := put(t, l, "2027-01", "update", first.Revision, totals(40, 12))
	if second.Revision != 2 || second.LedgerRevision != 2 {
		t.Fatalf("update receipt: %+v", second)
	}
	rows, err := l.ListDrafts(admin)
	if err != nil || len(rows) != 1 || rows[0].Revision != second.Revision || !rows[0].CreatedAt.Equal(d.CreatedAt) || !rows[0].UpdatedAt.Equal(*now) {
		t.Fatalf("draft list: %+v, %v", rows, err)
	}
	audit, err := l.Audit(admin)
	if err != nil || len(audit) != 2 {
		t.Fatalf("audit: %+v, %v", audit, err)
	}
	for i, a := range audit {
		if a.ActorID != admin.ID || a.Month != "2027-01" || a.Action != finance.DraftSaved || a.PreviousRevision != uint64(i) || a.Revision != uint64(i+1) || a.LedgerRevision != a.Revision || a.At.Location() != time.UTC {
			t.Fatalf("audit[%d]: %+v", i, a)
		}
	}
	if !audit[0].At.Equal(d.CreatedAt) || !audit[1].At.Equal(*now) {
		t.Fatalf("wrong audit times: %+v", audit)
	}
}

func TestDraftInputValidation(t *testing.T) {
	l, _ := newLedger(t)
	for _, month := range []finance.Month{"", "2026-1", "2026-00", "2026-13", "0000-01", "10000-01", "2026-01 ", "２０２６-01", "2026/01", "+123-01"} {
		if _, err := l.SaveDraft(admin, month, finance.Mutation{Key: "invalid"}, totals(0, 0)); !errors.Is(err, finance.ErrMonth) {
			t.Fatalf("month %q: %v", month, err)
		}
	}
	for _, code := range []string{"", "rub", "RUB ", "12A", "RÜB", "EURO"} {
		if _, err := finance.NewLedger(code, time.UTC, nil); !errors.Is(err, finance.ErrCurrency) {
			t.Fatalf("currency %q: %v", code, err)
		}
	}
	if _, err := finance.NewLedger("RUB", nil, nil); !errors.Is(err, finance.ErrLocation) {
		t.Fatalf("missing operator time zone: %v", err)
	}
	for _, code := range []string{"EUR", "rub", ""} {
		d := totals(0, 0)
		d.Currency = code
		if _, err := l.SaveDraft(admin, "2027-01", finance.Mutation{Key: "invalid"}, d); !errors.Is(err, finance.ErrCurrency) {
			t.Fatalf("mismatched currency %q: %v", code, err)
		}
	}
	if _, err := l.SaveDraft(admin, "2027-01", finance.Mutation{Key: "invalid"}, totals(-1, 0)); !errors.Is(err, finance.ErrNegativeTotal) {
		t.Fatalf("negative totals: %v", err)
	}
	if _, err := l.SaveDraft(admin, "2027-01", finance.Mutation{Key: " "}, totals(0, 0)); !errors.Is(err, finance.ErrMutationKey) {
		t.Fatalf("blank key: %v", err)
	}
	if _, err := l.GetDraft(admin, "2027-01"); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("failed writes created a draft: %v", err)
	}
	if r := put(t, l, "2027-01", "invalid", 0, totals(0, 0)); r.LedgerRevision != 1 {
		t.Fatalf("failures must not consume revisions or keys: %+v", r)
	}
}

func TestMutationReplayConflictsDoNotChangeDraft(t *testing.T) {
	l, _ := newLedger(t)
	m := finance.Mutation{Key: "same"}
	d := totals(40, 50)
	first := put(t, l, "2027-01", m.Key, 0, d)
	put(t, l, "2027-01", "later", first.Revision, totals(1, 2))
	got, err := l.SaveDraft(admin, "2027-01", m, d)
	if err != nil || got != first {
		t.Fatalf("same request after new edit: %+v, %v", got, err)
	}
	for _, tc := range []struct {
		actor finance.Actor
		month finance.Month
		rev   uint64
		draft finance.Draft
	}{
		{admin, "2027-02", 0, d},
		{admin, "2027-01", 2, d},
		{admin, "2027-01", 0, totals(41, 50)},
		{admin, "2027-01", 0, finance.Draft{Currency: "RUB", Expense: d.Expense}},
		{finance.Actor{Role: finance.Admin, ID: "other-admin"}, "2027-01", 0, d},
	} {
		if r, err := l.SaveDraft(tc.actor, tc.month, finance.Mutation{Key: m.Key, ExpectedRevision: tc.rev}, tc.draft); !errors.Is(err, finance.ErrReplayConflict) || r != (finance.Receipt{}) {
			t.Fatalf("key reuse did not conflict: %+v, %v", r, err)
		}
	}
	audit, err := l.Audit(admin)
	if err != nil || len(audit) != 2 {
		t.Fatalf("replay wrote audit: %+v, %v", audit, err)
	}
}

func TestConcurrentDraftWritesAcceptOnlyOneExpectedRevision(t *testing.T) {
	l, _ := newLedger(t)
	const month = "2027-01"
	first := put(t, l, month, "create", 0, totals(0, 0))
	type result struct {
		mutation finance.Mutation
		draft    finance.Draft
		receipt  finance.Receipt
		err      error
	}
	start := make(chan struct{})
	done := make(chan result, 2)
	for i, key := range []string{"edit-a", "edit-b"} {
		go func() {
			<-start
			d := totals(int64(i)+1, 0)
			m := finance.Mutation{Key: key, ExpectedRevision: first.Revision}
			r, err := l.SaveDraft(admin, month, m, d)
			done <- result{m, d, r, err}
		}()
	}
	close(start)
	a, b := <-done, <-done
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, finance.ErrRevision) {
		t.Fatalf("expected one success and one stale revision: %v / %v", a.err, b.err)
	}
	row, err := l.GetDraft(admin, month)
	if err != nil || row.Draft != a.draft || row.Revision != a.receipt.Revision {
		t.Fatalf("stored row does not match the winning edit: %v, %v", row, err)
	}
	if replay, err := l.SaveDraft(admin, month, a.mutation, a.draft); err != nil || replay != a.receipt {
		t.Fatalf("winning edit cannot be replayed: %v, %v", replay, err)
	}
}
