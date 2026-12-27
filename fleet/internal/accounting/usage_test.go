package accounting

import (
	"math"
	"testing"
	"time"
)

func sample(grant Receipt, seq, up, down uint64) Event {
	return Event{Seq: seq, Subscription: "sub", LocalCredential: "local", Epoch: 1, GrantID: grant.ID, Up: up, Down: down, ObservedAt: start}
}

func upload(s *Escrow, issuer Issuer, first uint64, events ...Event) (uint64, error) {
	return s.ApplyUsage(issuer, Batch{issuer.Incarnation, first, events})
}

func ack(t *testing.T, s *Escrow, issuer Issuer, want, first uint64, events ...Event) {
	t.Helper()
	got, err := upload(s, issuer, first, events...)
	requireError(t, err, nil)
	if got != want {
		t.Fatalf("ACK = %d, want %d", got, want)
	}
}

func TestUsageReplaysOnlyIdenticalPrefixAndReportsDurableCursor(t *testing.T) {
	s := fixture(t, Quota{Bytes: 20})
	a := claim(t, s, realA, "a", 10).Grant
	b := claim(t, s, realB, "b", 10).Grant
	one, two := sample(a, 1, 2, 1), sample(a, 2, 0, 0)
	ack(t, s, realA, 1, 1, one)
	ack(t, s, realA, 2, 1, one, two)
	ack(t, s, realA, 2, 1, one)
	ack(t, s, realB, 1, 1, sample(b, 1, 1, 0))
	one.Down++
	_, err := upload(s, realA, 1, one, two)
	requireError(t, err, ErrConflict)
	ledger(t, s, 1, 4, 16, 0, 0)
}

func TestBadSuffixRollsBackEventsCursorAndSpend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Event)
		want   error
	}{
		{"gap", func(e *Event) { e.Seq++ }, ErrConflict},
		{"before_start", func(e *Event) { e.ObservedAt = start.Add(-time.Nanosecond) }, ErrConflict},
		{"at_expiry", func(e *Event) { e.ObservedAt = start.Add(trancheTTL) }, ErrConflict},
		{"missing_grant", func(e *Event) { e.GrantID = "" }, ErrConflict},
		{"unknown_epoch", func(e *Event) { e.Epoch = 0 }, ErrStale},
		{"forged_binding", func(e *Event) { e.LocalCredential = "unauthorized" }, ErrScope},
		{"tranche_overdraft", func(e *Event) { e.Up = 9 }, ErrConflict},
		{"direction_overflow", func(e *Event) { e.Up, e.Down = math.MaxUint64, 1 }, ErrOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture(t, Quota{Bytes: 10})
			g := claim(t, s, realA, "a", 10).Grant
			one, two := sample(g, 1, 2, 0), sample(g, 2, 1, 0)
			tc.change(&two)
			got, err := upload(s, realA, 1, one, two)
			requireError(t, err, tc.want)
			if got != 0 {
				t.Fatalf("returned partial ACK %d", got)
			}
			ledger(t, s, 1, 0, 10, 0, 0)
			one.Up = 5 // Would conflict if the original prefix had leaked.
			ack(t, s, realA, 1, 1, one)
			ledger(t, s, 1, 5, 5, 0, 0)
		})
	}
}

func TestUsageRequiresCurrentIssuingScopeAndFirstSequence(t *testing.T) {
	s := fixture(t, Quota{Bytes: 10})
	g := claim(t, s, realA, "a", 10).Grant
	for _, tc := range []struct {
		name   string
		issuer Issuer
		first  uint64
		seq    uint64
		err    error
	}{
		{"foreign_real", realB, 1, 1, ErrScope},
		{"declared_first_mismatch", realA, 2, 1, ErrConflict},
		{"fresh_stream_gap", realA, 2, 2, ErrConflict},
		{"zero_sequence", realA, 0, 0, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := upload(s, tc.issuer, tc.first, sample(g, tc.seq, 1, 0))
			requireError(t, err, tc.err)
			ledger(t, s, 1, 0, 10, 0, 0)
		})
	}
}

func TestUnlimitedNeverGrantsButTracksUsageWithoutOverflow(t *testing.T) {
	s := fixture(t, Quota{Unlimited: true})
	_, err := s.Claim(realA, ask("a", 1), start)
	requireError(t, err, ErrConflict)
	withGrant := sample(Receipt{ID: "unexpected"}, 1, 1, 0)
	_, err = upload(s, realA, 1, withGrant)
	requireError(t, err, ErrConflict)
	g := Receipt{}
	_, err = upload(s, realA, 1, sample(g, 1, math.MaxUint64, 0), sample(g, 2, 1, 0))
	requireError(t, err, ErrOverflow)
	b, err := s.Balance("sub", 1)
	requireError(t, err, nil)
	if b.Spent != 0 {
		t.Fatalf("overflow committed: %+v", b)
	}
	ack(t, s, realA, 1, 1, sample(g, 1, math.MaxUint64-1, 0))
	ack(t, s, realB, 1, 1, sample(g, 1, 0, 1))
	_, err = upload(s, realB, 2, sample(g, 2, 1, 0))
	requireError(t, err, ErrOverflow)
	b, err = s.Balance("sub", 1)
	requireError(t, err, nil)
	if !b.Quota.Unlimited || b.Spent != math.MaxUint64 || b.Available != nil || b.Reserved != 0 || b.Quarantined != 0 || len(b.ByReal) != 0 {
		t.Fatalf("unlimited balance = %+v", b)
	}
	zero := fixture(t, Quota{})
	_, err = zero.Claim(realA, ask("a", 1), start)
	requireError(t, err, ErrConflict)
	ledger(t, zero, 1, 0, 0, 0, 0)
}
