//go:build linux

package assignment

import (
	"errors"
	"sync"
	"testing"
)

func TestConcurrentOldApplyAndFenceNeverOverlapTarget(t *testing.T) {
	_, m, r := setup(t)
	stage(t, m, source)
	applied(t, m, source)
	next := source
	next.DocumentRevision = "30"
	must(t, m.Receive(source.Scope, next))
	old := prepare(t, m, next)
	target := targetDocument()
	stage(t, m, target)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var oldErr, fenceErr, targetErr error
	wg.Go(func() {
		<-start
		_, oldErr = m.Apply(old)
	})
	wg.Go(func() {
		<-start
		fenceErr = m.Fence(source.Scope)
	})
	wg.Go(func() {
		<-start
		a, err := m.Prepare(target.Scope, target.Cursor())
		if err == nil {
			_, err = m.Apply(a)
		}
		targetErr = err
	})
	close(start)
	wg.Wait()
	must(t, fenceErr)
	if oldErr != nil && !errors.Is(oldErr, ErrStale) {
		t.Fatalf("old apply: %v", oldErr)
	}
	if targetErr != nil && !errors.Is(targetErr, ErrBlocked) {
		t.Fatalf("target apply: %v", targetErr)
	}
	applied(t, m, target) // if the racing prepare ran first, retry explicitly
	if r.peak != 1 || len(r.active) != 1 || r.active[target.Scope] != target {
		t.Fatalf("runtime overlap or wrong final owner: %+v", r)
	}
}

func TestFenceTransportFailureLeavesDurableRetirement(t *testing.T) {
	dir, m, r := setup(t)
	stage(t, m, source)
	applied(t, m, source)
	target := targetDocument()
	stage(t, m, target)
	r.fenceError = errors.New("fixture fence unavailable")
	wantError(t, m.Fence(source.Scope), r.fenceError)
	m = reopen(t, dir, m, r)
	_, err := m.Prepare(target.Scope, target.Cursor())
	wantError(t, err, ErrBlocked)
	_, err = m.Prepare(source.Scope, source.Cursor())
	wantError(t, err, ErrBlocked)
	if r.active[source.Scope] != source || r.applies != 1 {
		t.Fatal("transport failure granted a new runtime or removed the old one")
	}
	r.fenceError = nil
	must(t, m.Fence(source.Scope))
	applied(t, m, target)
}
