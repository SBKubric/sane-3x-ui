package accounting

import (
	"testing"
	"time"
)

func stopFor(g Receipt, ref string) StopEvidence {
	return StopEvidence{GrantID: g.ID, Issuer: g.Issuer, Epoch: g.Epoch, Ref: ref}
}

func closeFor(g Receipt, proof string, cursor, used uint64, key string) CloseRequest {
	return CloseRequest{GrantID: g.ID, Key: key, IfMatch: g.ETag, Proof: proof, FinalCursor: cursor, FinalConsumed: used}
}

func TestLostContactAndExpiryNeverReleaseOrExtendGrants(t *testing.T) {
	s := fixture(t, Quota{Bytes: 40})
	g := claim(t, s, realA, "original", 40).Grant
	ack(t, s, realA, 1, 1, sample(g, 1, 10, 0))
	requireError(t, s.SetContact(realA, false), nil)
	for _, key := range []string{"original", "extension"} {
		_, err := s.Claim(realA, ask(key, 40), start.Add(time.Minute))
		requireError(t, err, ErrUnavailable)
	}
	ledger(t, s, 1, 10, 0, 30, 0)
	if r := claim(t, s, realB, "pending", 1); !r.Pending {
		t.Fatalf("no capacity may be reclaimed after contact loss: %+v", r)
	}
	requireError(t, s.QuarantineExpired(g.NotAfter), nil)
	requireError(t, s.SetContact(realA, true), nil)
	r, err := s.Claim(realA, ask("original", 40), g.NotAfter.Add(time.Minute))
	requireError(t, err, nil)
	if r.Grant != g {
		t.Fatalf("grant was extended or changed: %+v -> %+v", g, r.Grant)
	}
	ack(t, s, realA, 2, 2, sampleBeforeExpiry(g, 2))
	ledger(t, s, 1, 11, 0, 29, 0)
}

func sampleBeforeExpiry(g Receipt, seq uint64) Event {
	e := sample(g, seq, 1, 0)
	e.ObservedAt = g.NotAfter.Add(-time.Nanosecond)
	return e
}

func TestCheckpointUsesIssuingWatermarkWithoutFollowingOtherGrants(t *testing.T) {
	s := fixture(t, Quota{Bytes: 30})
	g := claim(t, s, realA, "a", 10).Grant
	other := claim(t, s, realA, "other", 10).Grant
	unused := claim(t, s, realB, "unused", 10).Grant
	ack(t, s, realA, 3, 1, sample(other, 1, 2, 0), sample(g, 2, 1, 0), sample(other, 3, 3, 0))
	stop := stopFor(g, "own-cut")
	requireError(t, s.RecordStop(stop), nil)
	requireError(t, s.RecordFinalCheckpoint(FinalCheckpoint{StopEvidence: stop, Cursor: 1, Consumed: 1}), ErrConflict)
	requireError(t, s.RecordFinalCheckpoint(FinalCheckpoint{StopEvidence: stop, Cursor: 2, Consumed: 1}), nil)
	requireError(t, s.Close(realA, closeFor(g, stop.Ref, 2, 1, "close")), nil)
	ledger(t, s, 1, 6, 15, 0, 9)

	empty := stopFor(unused, "verified-zero")
	requireError(t, s.Close(realB, closeFor(unused, empty.Ref, 0, 0, "zero")), ErrConflict)
	requireError(t, s.RecordStop(empty), nil)
	requireError(t, s.RecordFinalCheckpoint(FinalCheckpoint{StopEvidence: empty, Cursor: 0, Consumed: 1}), ErrConflict)
	requireError(t, s.RecordFinalCheckpoint(FinalCheckpoint{StopEvidence: empty, Cursor: 0, Consumed: 0}), nil)
	requireError(t, s.Close(realB, closeFor(unused, empty.Ref, 0, 0, "zero")), nil)
	ledger(t, s, 1, 6, 5, 0, 19)
}

func TestDelayedEmptyCheckpointReclaimsOnlyWithMatchingStop(t *testing.T) {
	for _, first := range []string{"stop", "checkpoint"} {
		t.Run(first, func(t *testing.T) {
			s := fixture(t, Quota{Bytes: 20})
			g := claim(t, s, realA, "g", 10).Grant
			h := claim(t, s, realA, "h", 10).Grant
			proof := stopFor(g, "verified-empty-cut")
			cp := FinalCheckpoint{StopEvidence: proof}
			req := closeFor(g, proof.Ref, 0, 0, "close")
			if first == "stop" {
				requireError(t, s.RecordStop(proof), nil)
			}
			ack(t, s, realA, 1, 1, sample(h, 1, 2, 0))
			requireError(t, s.Close(realA, req), ErrConflict)
			for _, tc := range []struct {
				name   string
				change func(*FinalCheckpoint)
				want   error
			}{
				{"absent_evidence_ref", func(c *FinalCheckpoint) { c.Ref = "" }, ErrInvalid},
				{"wrong_epoch", func(c *FinalCheckpoint) { c.Epoch++ }, ErrStale},
				{"wrong_issuer", func(c *FinalCheckpoint) { c.Issuer = realB }, ErrScope},
				{"zero_cursor_positive_consumption", func(c *FinalCheckpoint) { c.Consumed = 1 }, ErrConflict},
				{"future_cursor", func(c *FinalCheckpoint) { c.Cursor = 2 }, ErrConflict},
			} {
				t.Run(tc.name, func(t *testing.T) {
					bad := cp
					tc.change(&bad)
					requireError(t, s.RecordFinalCheckpoint(bad), tc.want)
				})
			}
			requireError(t, s.RecordFinalCheckpoint(cp), nil)
			ledger(t, s, 1, 2, 8, 10, 0)
			if first == "checkpoint" {
				requireError(t, s.Close(realA, req), ErrConflict)
				requireError(t, s.RecordStop(stopFor(g, "unmatched-cut")), ErrConflict)
				requireError(t, s.RecordStop(proof), nil)
			}
			requireError(t, s.Close(realA, req), nil)
			requireError(t, s.Close(realA, req), nil)
			ledger(t, s, 1, 2, 8, 0, 10)
		})
	}
}

func TestEmptyCheckpointCannotPrecedeGrantsOwnEvent(t *testing.T) {
	s := fixture(t, Quota{Bytes: 10})
	g := claim(t, s, realA, "g", 10).Grant
	ack(t, s, realA, 1, 1, sample(g, 1, 0, 0)) // A real zero delta still advances this grant's cursor.
	proof := stopFor(g, "old-cut")
	requireError(t, s.RecordStop(proof), nil)
	requireError(t, s.RecordFinalCheckpoint(FinalCheckpoint{StopEvidence: proof}), ErrConflict)
	requireError(t, s.Close(realA, closeFor(g, proof.Ref, 0, 0, "close")), ErrConflict)
	ledger(t, s, 1, 0, 0, 10, 0)
}

func TestCloseRequiresMatchingStopAndDurableCheckpoint(t *testing.T) {
	for _, first := range []string{"stop", "checkpoint"} {
		t.Run(first, func(t *testing.T) {
			s := fixture(t, Quota{Bytes: 40})
			g := claim(t, s, realA, "grant", 40).Grant
			ack(t, s, realA, 1, 1, sample(g, 1, 10, 0))
			pending := claim(t, s, realB, "pending", 26)
			if !pending.Pending {
				t.Fatal("expected RESERVED_PENDING")
			}
			stop := stopFor(g, "verified-terminal-cut")
			checkpoint := FinalCheckpoint{StopEvidence: stop, Cursor: 1, Consumed: 14}
			closeReq := closeFor(g, stop.Ref, 1, 14, "close")
			requireError(t, s.Close(realA, closeReq), ErrConflict)
			if first == "stop" {
				requireError(t, s.RecordStop(stop), nil)
				ledger(t, s, 1, 10, 0, 30, 0)
			} else {
				requireError(t, s.RecordFinalCheckpoint(checkpoint), nil)
				ledger(t, s, 1, 14, 0, 26, 0)
			}
			requireError(t, s.Close(realA, closeReq), ErrConflict)
			bad := []FinalCheckpoint{checkpoint, checkpoint, checkpoint, checkpoint}
			bad[0].Cursor = 2
			bad[1].Consumed = 9
			bad[2].Consumed = 41
			bad[3].Ref = "different-cut"
			for _, cp := range bad {
				requireError(t, s.RecordFinalCheckpoint(cp), ErrConflict)
			}
			requireError(t, s.RecordStop(stopFor(g, "different-cut")), ErrConflict)
			requireError(t, s.RecordStop(stop), nil)
			requireError(t, s.RecordFinalCheckpoint(checkpoint), nil)
			_, err := upload(s, realA, 2, sample(g, 2, 1, 0))
			requireError(t, err, ErrConflict)
			stale := closeReq
			stale.IfMatch = `"other-etag"`
			requireError(t, s.Close(realA, stale), ErrStale)
			foreign := closeReq
			requireError(t, s.Close(realB, foreign), ErrScope)
			requireError(t, s.Close(realA, closeReq), nil)
			ledger(t, s, 1, 14, 0, 0, 26)
			requireError(t, s.Close(realA, closeReq), nil)
			freshClose := closeReq
			freshClose.Key = "fresh-close"
			requireError(t, s.Close(realA, freshClose), ErrStale)
			for _, change := range []func(*CloseRequest){
				func(r *CloseRequest) { r.FinalCursor++ }, func(r *CloseRequest) { r.FinalConsumed++ },
				func(r *CloseRequest) { r.IfMatch = `"other-etag"` }, func(r *CloseRequest) { r.Proof = "other-proof" },
			} {
				changed := closeReq
				change(&changed)
				requireError(t, s.Close(realA, changed), ErrIdempotency)
			}
			badReq := closeReq
			badReq.Proof = ""
			requireError(t, s.Close(realA, badReq), ErrInvalid)
			changedKey := closeReq
			changedKey.Key = "grant"
			requireError(t, s.Close(realA, changedKey), ErrIdempotency)
			_, err = s.Claim(realA, ask("close", 1), start)
			requireError(t, err, ErrIdempotency)
			if replay := claim(t, s, realB, "pending", 26); replay != pending {
				t.Fatalf("pending replay minted a grant: %+v", replay)
			}
			if fresh := claim(t, s, realB, "fresh", 26); fresh.Grant.Amount != 26 {
				t.Fatalf("fresh claim failed to use released capacity: %+v", fresh)
			}
			ledger(t, s, 1, 14, 26, 0, 0)
		})
	}
}

func TestReplacementCannotBorrowCursorAndOnlyOwnerReclaims(t *testing.T) {
	s := fixture(t, Quota{Bytes: 20})
	g := claim(t, s, realA, "grant", 10).Grant
	ack(t, s, realA, 1, 1, sample(g, 1, 2, 0))
	next := realA
	next.Incarnation = "inc-A2"
	next.Generation++
	requireError(t, s.ReplaceReal(realA, next), nil)
	requireError(t, s.Bind(next, "local", "sub", 1), nil)
	ledger(t, s, 1, 2, 0, 8, 10)
	_, err := upload(s, realA, 1, sample(g, 1, 2, 0))
	requireError(t, err, ErrStale)
	_, err = upload(s, next, 2, sample(g, 2, 1, 0))
	requireError(t, err, ErrConflict)
	_, err = upload(s, next, 1, sample(g, 1, 1, 0))
	requireError(t, err, ErrStale)
	requireError(t, s.SetPolicy(Policy{Subscription: "other", Epoch: 1, Quota: Quota{Unlimited: true}}), nil)
	requireError(t, s.Bind(next, "other-local", "other", 1), nil)
	other := Event{Seq: 1, Subscription: "other", LocalCredential: "other-local", Epoch: 1, ObservedAt: start, Up: 3}
	ack(t, s, next, 1, 1, other) // Equal numeric cursor, different issuer.
	_, err = s.Claim(realA, ask("grant", 10), start)
	requireError(t, err, ErrStale)
	_, err = s.Claim(realB, ask("frozen", 1), start)
	requireError(t, err, ErrUnavailable)
	stop := stopFor(g, "stop")
	checkpoint := FinalCheckpoint{StopEvidence: stop, Cursor: 1, Consumed: 2}
	requireError(t, s.RecordStop(stop), nil)
	wrong := checkpoint
	wrong.Issuer = next
	requireError(t, s.RecordFinalCheckpoint(wrong), ErrStale)
	requireError(t, s.Reconcile(g.ID), ErrConflict)
	requireError(t, s.RecordFinalCheckpoint(checkpoint), nil)
	closeReq := closeFor(g, stop.Ref, 1, 2, "close")
	requireError(t, s.Close(realA, closeReq), ErrStale)
	requireError(t, s.Close(next, closeReq), ErrStale)
	requireError(t, s.Reconcile(g.ID), nil)
	requireError(t, s.Reconcile(g.ID), nil)
	ledger(t, s, 1, 2, 0, 0, 18)
	n := claim(t, s, next, "new", 18).Grant
	ack(t, s, next, 2, 2, sample(n, 2, 1, 0))
	ledger(t, s, 1, 3, 17, 0, 0)
	requireError(t, s.ReplaceReal(next, realA), ErrStale)
	ack(t, s, next, 2, 2, sample(n, 2, 1, 0))
	ledger(t, s, 1, 3, 17, 0, 0)
}
