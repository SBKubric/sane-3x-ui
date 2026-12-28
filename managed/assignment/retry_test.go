//go:build linux

package assignment

import (
	"errors"
	"testing"
)

func reopen(t *testing.T, dir string, m *Machine, r *fakeRuntime) *Machine {
	t.Helper()
	must(t, m.Close())
	fresh, err := Open(dir, source.Scope.NodeID, r)
	must(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	return fresh
}

func TestFailedApplyRetriesWithoutNewReceipt(t *testing.T) {
	dir, m, r := setup(t)
	stage(t, m, source)
	applied(t, m, source)
	next := source
	next.DocumentRevision = "30"
	must(t, m.Receive(source.Scope, next))
	failed := errors.New("fixture apply failed")
	r.applyError = failed
	p, err := m.Apply(prepare(t, m, next))
	wantError(t, err, failed)
	if p != (Proof{}) || r.active[source.Scope] != source {
		t.Fatal("runtime failure fabricated proof or changed the old runtime")
	}
	m = reopen(t, dir, m, r)
	s, err := m.Status(source.Scope)
	must(t, err)
	if s.ReceivedDocumentRevision != "30" || s.AppliedDocumentRevision != "29" {
		t.Fatalf("failed apply lost receipt or advanced applied revision: %+v", s)
	}
	// Unchanged redelivery is idempotent and a matching 304 needs no
	// Receive at all. Only explicit reconciliation retries the runtime.
	must(t, m.Receive(source.Scope, next))
	if r.applies != 2 {
		t.Fatal("redelivery called the runtime")
	}
	c, ok := m.Cursor(source.Scope)
	if !ok || c != next.Cursor() {
		t.Fatal("304 could not be tied to the durable document")
	}
	r.applyError = nil
	a, err := m.Prepare(source.Scope, c)
	must(t, err)
	p, err = m.Apply(a)
	must(t, err)
	if p.Document != next || r.applies != 3 || r.active[source.Scope] != next {
		t.Fatal("unchanged durable document was not retried")
	}
	if again := applied(t, m, next); again != p || r.applies != 3 {
		t.Fatal("successful exact retry restarted the runtime")
	}
}

func TestOldAttemptCannotExecuteAcrossRestartOrSupersession(t *testing.T) {
	dir, m, r := setup(t)
	stage(t, m, source)
	applied(t, m, source)
	old := prepare(t, m, source)
	m = reopen(t, dir, m, r)
	if r.applies != 1 {
		t.Fatal("reopen replayed runtime")
	}
	newIncarnation := source.Scope
	newIncarnation.Incarnation = targetDocument().Scope.Incarnation
	_, err := m.Prepare(newIncarnation, source.Cursor())
	wantError(t, err, ErrScope)
	fresh := prepare(t, m, source)
	_, err = m.Apply(old)
	wantError(t, err, ErrStale)
	p, err := m.Apply(fresh)
	must(t, err)
	if p.Document != source || r.applies != 2 {
		t.Fatal("fresh apply did not reconfirm the runtime after restart")
	}
	old = prepare(t, m, source)
	next := source
	next.DocumentRevision = "30"
	must(t, m.Receive(source.Scope, next))
	_, err = m.Apply(old)
	wantError(t, err, ErrStale)
	if r.applies != 2 {
		t.Fatal("delayed attempt applied superseded document")
	}
	old = prepare(t, m, next)
	fresh = prepare(t, m, next)
	_, err = m.Apply(old)
	wantError(t, err, ErrStale)
	_, err = m.Apply(fresh)
	must(t, err)
	if r.applies != 3 || r.active[source.Scope] != next {
		t.Fatal("stale attempt interfered with a current attempt")
	}
}
