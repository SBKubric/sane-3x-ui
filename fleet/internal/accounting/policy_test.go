package accounting

import (
	"math"
	"reflect"
	"testing"
	"time"
)

func TestEpochAdvanceKeepsHistoricalSpendAndClaimReplay(t *testing.T) {
	s := fixture(t, Quota{Bytes: 40})
	g := claim(t, s, realA, "old", 40).Grant
	original := sample(g, 1, 10, 0)
	ack(t, s, realA, 1, 1, original)
	policy := Policy{Subscription: "sub", Epoch: 2, Quota: Quota{Bytes: 20}, AllowClaims: true}
	requireError(t, s.AdvanceEpoch(1, policy), ErrConflict)
	ledger(t, s, 1, 10, 30, 0, 0)
	_, err := s.Balance("sub", 2)
	requireError(t, err, ErrStale)
	requireError(t, s.RecordStop(stopFor(g, "old-fence")), nil)
	requireError(t, s.AdvanceEpoch(1, policy), nil)
	requireError(t, s.AdvanceEpoch(1, policy), ErrStale)
	ledger(t, s, 1, 10, 0, 30, 0)
	ledger(t, s, 2, 0, 0, 0, 20)
	r, err := s.Claim(realA, ask("old", 40), start.Add(time.Minute))
	requireError(t, err, nil)
	if r.Grant != g {
		t.Fatalf("old epoch replay changed: %+v", r)
	}
	_, err = s.Claim(realA, ask("fresh-old", 1), start)
	requireError(t, err, ErrStale)
	_, err = s.Claim(realA, ClaimRequest{"sub", 2, "unbound-new", 1}, start)
	requireError(t, err, ErrScope)
	requireError(t, s.Bind(realA, "local", "sub", 2), nil)
	active, err := s.Claim(realA, ClaimRequest{"sub", 2, "new", 20}, start.Add(time.Hour))
	requireError(t, err, nil)
	second := sample(g, 2, 4, 0)
	ack(t, s, realA, 2, 1, original, second)
	ack(t, s, realA, 2, 2, second)
	ledger(t, s, 1, 14, 0, 26, 0)
	ledger(t, s, 2, 0, 20, 0, 0)
	forged := sample(g, 3, 5, 0)
	forged.Epoch = 2
	_, err = upload(s, realA, 3, forged)
	requireError(t, err, ErrStale)
	newSample := sample(active.Grant, 3, 5, 0)
	newSample.Epoch, newSample.ObservedAt = 2, active.Grant.NotBefore
	ack(t, s, realA, 3, 3, newSample)
	ledger(t, s, 1, 14, 0, 26, 0)
	ledger(t, s, 2, 5, 15, 0, 0)
}

func TestPolicyShrinkCannotDropHeldBytesAndTotalsArePerReal(t *testing.T) {
	s := fixture(t, Quota{Bytes: 50})
	first := claim(t, s, realA, "a1", 10).Grant
	claim(t, s, realA, "a2", 5)
	claim(t, s, realB, "b1", 8)
	ack(t, s, realA, 1, 1, sample(first, 1, 3, 0))
	requireError(t, s.RecordStop(stopFor(first, "first-only")), nil)
	b, err := s.Balance("sub", 1)
	requireError(t, err, nil)
	want := []RealBalance{{Chain: "A", Node: "a", Reserved: 5, Quarantined: 7}, {Chain: "B", Node: "b", Reserved: 8}}
	if !reflect.DeepEqual(b.ByReal, want) {
		t.Fatalf("by real = %+v want %+v", b.ByReal, want)
	}
	for _, n := range []uint64{2, 22} {
		requireError(t, s.SetPolicy(Policy{Subscription: "sub", Epoch: 1, Quota: Quota{Bytes: n}}), ErrConflict)
		ledger(t, s, 1, 3, 13, 7, 27)
	}
	deadline := start.Add(time.Minute)
	p := Policy{Subscription: "sub", Epoch: 1, Quota: Quota{Bytes: 23}, AllowClaims: true, ExpiresAt: &deadline}
	requireError(t, s.SetPolicy(p), ErrConflict) // Two grants could still spend past the new deadline.
	p.ExpiresAt, p.AllowClaims = nil, false
	requireError(t, s.SetPolicy(p), nil)
	_, err = s.Claim(realA, ask("frozen", 1), start)
	requireError(t, err, ErrConflict)
	ledger(t, s, 1, 3, 13, 7, 0)
}

func TestClaimCapExpiryAndTrueExhaustion(t *testing.T) {
	s := fixture(t, Quota{Bytes: math.MaxUint64})
	deadline := start.Add(time.Minute)
	p := Policy{Subscription: "sub", Epoch: 1, Quota: Quota{Bytes: math.MaxUint64}, AllowClaims: true, ExpiresAt: &deadline}
	requireError(t, s.SetPolicy(p), nil)
	r := claim(t, s, realA, "max", math.MaxUint64)
	if r.Grant.Amount != trancheCap || !r.Grant.NotAfter.Equal(deadline) {
		t.Fatalf("wrong amount/window: %+v", r)
	}
	requireError(t, s.QuarantineExpired(deadline.Add(-time.Nanosecond)), nil)
	ledger(t, s, 1, 0, trancheCap, 0, math.MaxUint64-trancheCap)
	requireError(t, s.QuarantineExpired(deadline), nil)
	ledger(t, s, 1, 0, 0, trancheCap, math.MaxUint64-trancheCap)
	_, err := s.Claim(realB, ask("past-policy", 1), deadline)
	requireError(t, err, ErrConflict)

	s = fixture(t, Quota{Bytes: 5})
	g := claim(t, s, realA, "all", 10).Grant
	if g.Amount != 5 {
		t.Fatalf("claim exceeded availability: %+v", g)
	}
	ack(t, s, realA, 1, 1, sample(g, 1, 5, 0))
	_, err = s.Claim(realB, ask("fully-exhausted", 1), start)
	requireError(t, err, ErrConflict)
	ledger(t, s, 1, 5, 0, 0, 0)
}

func TestOverflowCannotAdvanceEpochOrConsumeClaimKey(t *testing.T) {
	s := fixture(t, Quota{Bytes: 10})
	_, err := s.Claim(realA, ask("retry", 10), time.Date(9999, 12, 31, 23, 30, 0, 0, time.UTC))
	requireError(t, err, ErrOverflow)
	ledger(t, s, 1, 0, 0, 0, 10)
	if r := claim(t, s, realA, "retry", 5); r.Grant.ID != "sim-grant-1" || r.Grant.Amount != 5 {
		t.Fatalf("failed claim changed allocator or replay key: %+v", r)
	}
	s = NewEscrow()
	requireError(t, s.SetPolicy(Policy{Subscription: "sub", Epoch: math.MaxUint64, Quota: Quota{Bytes: 7}}), nil)
	requireError(t, s.AdvanceEpoch(math.MaxUint64, Policy{Subscription: "sub"}), ErrOverflow)
	ledger(t, s, math.MaxUint64, 0, 0, 0, 7)
	_, err = s.Balance("sub", 0)
	requireError(t, err, ErrStale)
}

func TestExplicitEarliestExpiryDoesNotMeanNoExpiry(t *testing.T) {
	oldest, err := time.Parse(time.RFC3339, "0001-01-01T00:00:00Z")
	requireError(t, err, nil)
	s := fixture(t, Quota{Bytes: 10})
	p := Policy{Subscription: "sub", Epoch: 1, Quota: Quota{Bytes: 10}, AllowClaims: true, ExpiresAt: &oldest}
	requireError(t, s.SetPolicy(p), nil)
	cut := s.Snapshot()
	oldest = start.Add(24 * time.Hour) // A committed policy cannot retain the caller's pointer.
	r, err := s.Claim(realA, ask("at-expiry", 5), start)
	requireError(t, err, ErrConflict)
	if r != (ClaimResult{}) {
		t.Fatalf("explicit expiry returned a grant: %+v", r)
	}
	ledger(t, s, 1, 0, 0, 0, 10)
	p.ExpiresAt = nil
	requireError(t, s.SetPolicy(p), nil)
	if open := claim(t, s, realA, "at-expiry", 5); open.Grant.Amount != 5 || !open.Grant.NotAfter.Equal(start.Add(trancheTTL)) {
		t.Fatalf("nil deadline did not open a finite tranche: %+v", open)
	}
	restored, err := RestoreEscrow(cut)
	requireError(t, err, nil)
	_, err = restored.Claim(realA, ask("at-expiry", 5), start)
	requireError(t, err, ErrConflict)
	ledger(t, restored, 1, 0, 0, 0, 10)
	requireError(t, restored.SetPolicy(p), nil)
	unchanged, err := RestoreEscrow(cut)
	requireError(t, err, nil)
	_, err = unchanged.Claim(realA, ask("at-expiry", 5), start)
	requireError(t, err, ErrConflict)
}

func TestExpiryComparesInstantsAndCutsOutstandingSpendingRights(t *testing.T) {
	s := fixture(t, Quota{Bytes: 10})
	deadline := start.Add(time.Minute)
	p := Policy{Subscription: "sub", Epoch: 1, Quota: Quota{Bytes: 10}, AllowClaims: true, ExpiresAt: &deadline}
	requireError(t, s.SetPolicy(p), nil)
	g := claim(t, s, realA, "original", 5).Grant
	otherZone := deadline.In(time.FixedZone("other", 60*60))
	p.ExpiresAt = &otherZone
	requireError(t, s.SetPolicy(p), nil) // A distinct pointer and zone, but no shortening.
	_, err := s.Claim(realA, ask("boundary", 1), otherZone)
	requireError(t, err, ErrConflict)
	var explicitZero time.Time
	p.ExpiresAt = &explicitZero
	requireError(t, s.SetPolicy(p), ErrConflict) // Must not cut G's existing right without a stop.
	ledger(t, s, 1, 0, 5, 0, 5)
	requireError(t, s.RecordStop(stopFor(g, "expiry-fence")), nil)
	requireError(t, s.SetPolicy(p), nil)
	_, err = s.Claim(realA, ask("new", 1), start)
	requireError(t, err, ErrConflict)
	ledger(t, s, 1, 0, 0, 5, 5)
}

func TestUnlimitedNeverMintsWithNilOrExplicitExpiry(t *testing.T) {
	for _, expiresAt := range []*time.Time{nil, new(time.Time)} {
		s := fixture(t, Quota{Unlimited: true})
		requireError(t, s.SetPolicy(Policy{Subscription: "sub", Epoch: 1, Quota: Quota{Unlimited: true}, AllowClaims: true, ExpiresAt: expiresAt}), nil)
		_, err := s.Claim(realA, ask("no-grant", 1), start)
		requireError(t, err, ErrConflict)
		b, err := s.Balance("sub", 1)
		requireError(t, err, nil)
		if !b.Quota.Unlimited || b.Available != nil || b.Reserved != 0 || b.Quarantined != 0 {
			t.Fatalf("expiry changed unlimited quota: %+v", b)
		}
	}
}

func TestSnapshotRestoresReceiptEvidenceCursorAndPending(t *testing.T) {
	s := fixture(t, Quota{Bytes: 10})
	g := claim(t, s, realA, "grant", 10).Grant
	one := sample(g, 1, 3, 0)
	ack(t, s, realA, 1, 1, one)
	pending := claim(t, s, realB, "pending", 7)
	proof := stopFor(g, "verified-final")
	requireError(t, s.RecordStop(proof), nil)
	cp := FinalCheckpoint{StopEvidence: proof, Cursor: 1, Consumed: 3}
	request := closeFor(g, proof.Ref, 1, 3, "close")
	cut := s.Snapshot()
	requireError(t, s.RecordFinalCheckpoint(cp), nil)
	requireError(t, s.Close(realA, request), nil)
	closedCut := s.Snapshot()
	next := claim(t, s, realB, "next", 7).Grant

	r, err := RestoreEscrow(cut)
	requireError(t, err, nil)
	ledger(t, r, 1, 3, 0, 7, 0)
	requireError(t, r.Close(realA, request), ErrConflict)
	ack(t, r, realA, 1, 1, one)
	changed := one
	changed.Up++
	_, err = upload(r, realA, 1, changed)
	requireError(t, err, ErrConflict)
	if prior := claim(t, r, realA, "grant", 10); prior.Grant != g {
		t.Fatalf("restart changed receipt: %+v", prior)
	}
	requireError(t, r.RecordFinalCheckpoint(cp), nil)
	requireError(t, r.Close(realA, request), nil)
	if after := claim(t, r, realB, "pending", 7); after != pending {
		t.Fatalf("restart changed pending receipt: %+v", after)
	}
	if after := claim(t, r, realB, "next", 7); after.Grant != next {
		t.Fatalf("restart lost deterministic allocator state: %+v", after)
	}

	r, err = RestoreEscrow(closedCut)
	requireError(t, err, nil)
	requireError(t, r.Close(realA, request), nil)
	ledger(t, r, 1, 3, 0, 0, 7)
	_, err = RestoreEscrow(Snapshot{})
	requireError(t, err, ErrInvalid)
}
