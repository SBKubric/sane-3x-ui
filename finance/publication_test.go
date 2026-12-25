package finance_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/coinman-dev/3ax-ui/v2/finance"
)

func current(t *testing.T, l *finance.Ledger, want bool) finance.Snapshot {
	t.Helper()
	snapshot, ok, err := l.ReadCurrent(subscriber)
	if err != nil || ok != want {
		t.Fatalf("current availability = %t, %v; want %t", ok, err, want)
	}
	if !ok && snapshot != (finance.Snapshot{}) {
		t.Fatal("an absent publication must not return any snapshot")
	}
	return snapshot
}

func publish(t *testing.T, l *finance.Ledger, month finance.Month, key string, rev uint64) finance.Receipt {
	t.Helper()
	r, err := l.Publish(admin, month, finance.Mutation{Key: key, ExpectedRevision: rev})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDraftPreviewPublishesOnlyExplicitlyAndWithdraws(t *testing.T) {
	l, now := newLedger(t)
	const month = "2027-01"
	d := totals(999_600, 1_000_000)
	d.OpeningBalance = finance.KnownMinor(-33_333)
	d.AdminNote = "synthetic private chain and note"
	first := put(t, l, month, "draft", 0, d)
	current(t, l, false)
	preview, err := l.Preview(admin, month, first.Revision)
	if err != nil || preview.Coverage().Status() != finance.Underfunded || preview.Coverage().DeficitMinor() != 400 {
		t.Fatalf("preview: %v, %v", preview, err)
	}
	current(t, l, false)
	pub := publish(t, l, month, "publish", first.Revision)
	original := current(t, l, true)
	if original.Projection() != preview || preview.Month() != month || preview.Currency() != "RUB" || !original.PublishedAt().Equal(*now) || original.PublishedAt().Location() != time.UTC || original.Revision() != 1 {
		t.Fatalf("unexpected snapshot: %+v", original)
	}
	*now = now.Add(time.Minute)
	next := put(t, l, month, "new-draft", pub.Revision, totals(12_000, 10_000))
	if got := current(t, l, true); got != original {
		t.Fatal("draft edit changed the published snapshot")
	}
	if _, err := l.Preview(admin, month, pub.Revision); !errors.Is(err, finance.ErrRevision) {
		t.Fatalf("stale preview: %v", err)
	}
	if _, err := l.Publish(admin, month, finance.Mutation{Key: "stale", ExpectedRevision: pub.Revision}); !errors.Is(err, finance.ErrRevision) {
		t.Fatalf("publishing stale draft: %v", err)
	}
	updated := publish(t, l, month, "republish", next.Revision)
	projected := current(t, l, true)
	if c := projected.Projection().Coverage(); c.Status() != finance.Covered || c.DeficitMinor() != 0 || !projected.PublishedAt().Equal(*now) || projected.Revision() != 2 {
		t.Fatalf("unexpected replacement: %+v", projected)
	}
	if g, err := l.Publish(admin, month, finance.Mutation{Key: "publish", ExpectedRevision: first.Revision}); err != nil || g != pub || current(t, l, true) != projected {
		t.Fatalf("old publish replay restored or changed snapshot: %+v, %v", g, err)
	}
	if _, err := l.Withdraw(admin, month, finance.Mutation{Key: "publish", ExpectedRevision: updated.Revision}); !errors.Is(err, finance.ErrReplayConflict) {
		t.Fatalf("replay key reused across operation kinds: %v", err)
	}
	m := finance.Mutation{Key: "withdraw", ExpectedRevision: updated.Revision}
	withdrawn, err := l.Withdraw(admin, month, m)
	if err != nil {
		t.Fatal(err)
	}
	current(t, l, false)
	if r, err := l.Withdraw(admin, month, m); err != nil || r != withdrawn {
		t.Fatalf("withdraw replay: %+v, %v", r, err)
	}
	publish(t, l, month, "publish-again", withdrawn.Revision)
	restored := current(t, l, true)
	if r, err := l.Withdraw(admin, month, m); err != nil || r != withdrawn || current(t, l, true) != restored || restored.Revision() <= projected.Revision() {
		t.Fatalf("withdraw replay hid newer snapshot or reused revision: %+v, %v", r, err)
	}
	audit, err := l.Audit(admin)
	if err != nil || len(audit) != 6 || audit[1].Action != finance.SnapshotPublished || audit[4].Action != finance.SnapshotWithdrawn {
		t.Fatalf("expected publish/withdraw audit only once each: %v, %v", audit, err)
	}
}

func TestPublicationRejectsIncompleteAndUnauthorisedRequests(t *testing.T) {
	l, _ := newLedger(t)
	const month = "2027-01"
	m := finance.Mutation{Key: "publish", ExpectedRevision: 1}
	if _, err := l.Publish(admin, month, m); !errors.Is(err, finance.ErrNotFound) {
		t.Fatalf("missing month publication: %v", err)
	}
	r := put(t, l, month, "incomplete", 0, finance.Draft{Currency: "RUB", Expense: finance.KnownMinor(0)})
	for _, unauthorized := range []finance.Actor{subscriber, {}, {Role: finance.Admin}} {
		if _, err := l.Preview(unauthorized, month, r.Revision); !errors.Is(err, finance.ErrForbidden) {
			t.Fatalf("preview authorization: %v", err)
		}
		if _, err := l.Publish(unauthorized, month, m); !errors.Is(err, finance.ErrForbidden) {
			t.Fatalf("publish authorization: %v", err)
		}
		if _, err := l.Withdraw(unauthorized, month, m); !errors.Is(err, finance.ErrForbidden) {
			t.Fatalf("withdraw authorization: %v", err)
		}
	}
	for _, unauthorized := range []finance.Actor{{}, {Role: finance.Subscriber}, {Role: 99, ID: "synthetic"}} {
		if s, ok, err := l.ReadCurrent(unauthorized); !errors.Is(err, finance.ErrForbidden) || ok || s != (finance.Snapshot{}) {
			t.Fatalf("current publication authorization: %v, %t, %v", s, ok, err)
		}
	}
	if _, err := l.Preview(admin, month, r.Revision); !errors.Is(err, finance.ErrIncomplete) {
		t.Fatalf("incomplete preview: %v", err)
	}
	if _, err := l.Publish(admin, month, m); !errors.Is(err, finance.ErrIncomplete) {
		t.Fatalf("incomplete publication: %v", err)
	}
	if _, err := l.Withdraw(admin, month, m); !errors.Is(err, finance.ErrNotPublished) {
		t.Fatalf("withdraw before publishing: %v", err)
	}
	fixed := put(t, l, month, "zero", r.Revision, totals(0, 0))
	publish(t, l, month, m.Key, fixed.Revision)
	c := current(t, l, true).Projection().Coverage()
	if _, hasPercent := c.Percent(); c.Status() != finance.NoExpenses || hasPercent || c.DeficitMinor() != 0 {
		t.Fatalf("explicit zero totals: %+v", c)
	}
}

func TestPublicationUsesOperatorMonthWithoutFallback(t *testing.T) {
	l, now := newLedger(t)
	dec := put(t, l, "2026-12", "dec", 0, totals(1, 2))
	publish(t, l, "2026-12", "publish-dec", dec.Revision)
	current(t, l, false) // Still December in UTC, already January for the operator.
	jan := put(t, l, "2027-01", "jan", 0, totals(2, 1))
	publish(t, l, "2027-01", "publish-jan", jan.Revision)
	original := current(t, l, true)
	if original.Projection().Month() != "2027-01" {
		t.Fatal("current month uses the wrong timezone")
	}
	d := totals(1, 2)
	d.OpeningBalance = finance.KnownMinor(100)
	put(t, l, "2026-12", "edit-dec", dec.Revision+1, d)
	expectBalances(t, l, "2027-01", finance.KnownMinor(99), finance.KnownMinor(1), finance.KnownMinor(100))
	if current(t, l, true) != original {
		t.Fatal("historical edit or carry altered published data")
	}
	*now = time.Date(2027, 1, 31, 21, 0, 0, 0, time.UTC)
	current(t, l, false)
}

func TestProjectionCannotCarryPrivateFieldsOrMarshalAnAlternateSchema(t *testing.T) {
	l, _ := newLedger(t)
	const month = "2027-01"
	d := totals(1_000_000, 1_000_000)
	d.AdminNote = "synthetic private note"
	d.OpeningBalance = finance.KnownMinor(-34_567)
	first := put(t, l, month, "draft", 0, d)
	pub := publish(t, l, month, "pub", first.Revision)
	original := current(t, l, true)
	d.Income = finance.KnownMinor(1_200_000)
	d.AdminNote = "different synthetic private note"
	d.OpeningBalance = finance.KnownMinor(12_345)
	newDraft := put(t, l, month, "edited", pub.Revision, d)
	extra, err := l.Preview(admin, month, newDraft.Revision)
	if err != nil || extra != original.Projection() {
		t.Fatalf("exact vs surplus or changed admin fields changed coverage projection: %v, %v", extra, err)
	}
	for _, tc := range []struct {
		v      any
		fields []string
	}{
		{original, []string{"projection", "publishedAt", "revision"}},
		{extra, []string{"month", "currency", "coverage"}},
		{extra.Coverage(), []string{"status", "percent", "deficit"}},
	} {
		typ := reflect.TypeOf(tc.v)
		if typ.NumField() != len(tc.fields) {
			t.Fatalf("%s has fields outside the public allowlist", typ)
		}
		for i, allowed := range tc.fields {
			if f := typ.Field(i); f.Name != allowed || f.IsExported() {
				t.Fatalf("%s has unexpected field %s", typ, f.Name)
			}
		}
		b, err := json.Marshal(tc.v)
		if err != nil || string(b) != "{}" {
			t.Fatalf("%s serialized without an FC adapter: %s (%v)", typ, b, err)
		}
	}
}
