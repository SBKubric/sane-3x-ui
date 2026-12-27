package accounting

import (
	"fmt"
	"time"
)

// StopEvidence is an owner-verified termination (including prevention of
// restart) of this specific grant's spending authority. Ref is a non-secret
// handle to that terminal cut, not proof by itself. Only the trusted owner may
// record evidence; agent requests can refer to it but cannot create it.
type StopEvidence struct {
	GrantID string
	Issuer  Issuer
	Epoch   uint64
	Ref     string
}

// FinalCheckpoint represents independently verified final consumption at a
// durable cursor in the issuing stream at the terminal cut, not at evidence
// receipt. Zero attests that no events were committed at that cut. Ref must
// match the separately verified stop. Consumed is cumulative.
type FinalCheckpoint struct {
	StopEvidence
	Cursor, Consumed uint64
}

type CloseRequest struct {
	GrantID, Key, IfMatch, Proof string
	FinalCursor, FinalConsumed   uint64
}

// SetContact reports owner-observed reachability, not verified termination.
// Restoration does not reset a stream or extend or reclassify its old grants.
func (e *Escrow) SetContact(issuer Issuer, online bool) error {
	return e.update(func(s *state) error {
		stream, err := s.authorize(issuer)
		if err != nil {
			return err
		}
		stream.online = online
		s.streams[issuer.stream()] = stream
		if !online {
			s.quarantine(func(g grantState) bool { return g.receipt.Issuer == issuer })
		}
		return nil
	})
}

// ReplaceReal changes transport authority, not proof that the predecessor has
// stopped. Its grants remain held until owner reconciliation.
func (e *Escrow) ReplaceReal(expected, replacement Issuer) error {
	return e.update(func(s *state) error {
		if expected.Chain != replacement.Chain {
			return ErrScope
		}
		if err := s.retireReal(expected); err != nil {
			return err
		}
		return s.installReal(replacement)
	})
}

func (e *Escrow) RetireReal(issuer Issuer) error {
	return e.update(func(s *state) error { return s.retireReal(issuer) })
}

func (s *state) retireReal(issuer Issuer) error {
	stream, err := s.authorize(issuer)
	if err != nil {
		return err
	}
	delete(s.current, issuer.Chain)
	stream.online = false
	s.streams[issuer.stream()] = stream
	s.quarantine(func(g grantState) bool { return g.receipt.Issuer == issuer })
	return nil
}

// QuarantineExpired classifies expiry at trusted now. No bytes are released.
func (e *Escrow) QuarantineExpired(now time.Time) error {
	return e.update(func(s *state) error {
		if !usableTime(now.UTC()) {
			return ErrUnavailable
		}
		s.quarantine(func(g grantState) bool { return !now.Before(g.receipt.NotAfter) })
		return nil
	})
}

func (s *state) quarantine(affected func(grantState) bool) {
	for id, g := range s.grants {
		if !g.closed && !g.quarantined && affected(g) {
			g.quarantined = true
			s.grants[id] = g
		}
	}
}

func (e *Escrow) RecordStop(proof StopEvidence) error {
	return e.update(func(s *state) error {
		g, err := s.evidenceGrant(proof)
		if err != nil {
			return err
		}
		if g.stopRef == proof.Ref {
			return nil
		}
		if g.closed || g.stopRef != "" || (g.checkpoint.Ref != "" && g.checkpoint.Ref != proof.Ref) {
			return ErrConflict
		}
		g.stopRef = proof.Ref
		g.quarantined = true
		s.grants[proof.GrantID] = g
		return nil
	})
}

func (e *Escrow) RecordFinalCheckpoint(cp FinalCheckpoint) error {
	return e.update(func(s *state) error {
		g, err := s.evidenceGrant(cp.StopEvidence)
		if err != nil {
			return err
		}
		if g.checkpoint == cp {
			return nil
		}
		watermark := s.streams[g.receipt.Issuer.stream()].cursor
		if g.closed || g.checkpoint.Ref != "" || (g.stopRef != "" && g.stopRef != cp.Ref) ||
			cp.Cursor > watermark || cp.Cursor < g.lastSeq || (cp.Cursor == 0 && cp.Consumed != 0) ||
			cp.Consumed < g.used || cp.Consumed > g.receipt.Amount {
			return ErrConflict
		}
		// Independently verified consumption not yet recorded as a delta is
		// accounted without fabricating direction or an event sequence. The
		// grant is sealed against new events to prevent double accounting.
		key := policyKey{g.receipt.Subscription, g.receipt.Epoch}
		b := s.buckets[key]
		b.spent, err = add(b.spent, cp.Consumed-g.used)
		if err != nil {
			return err
		}
		g.used, g.quarantined, g.checkpoint = cp.Consumed, true, cp
		s.buckets[key], s.grants[cp.GrantID] = b, g
		return nil
	})
}

func (s *state) evidenceGrant(proof StopEvidence) (grantState, error) {
	if proof.Ref == "" {
		return grantState{}, ErrInvalid
	}
	g, found := s.grants[proof.GrantID]
	if !found {
		return grantState{}, ErrScope
	}
	if err := matchIssuer(proof.Issuer, g.receipt.Issuer); err != nil {
		return grantState{}, err
	}
	if proof.Epoch != g.receipt.Epoch {
		return grantState{}, ErrStale
	}
	return g, nil
}

func (e *Escrow) Close(issuer Issuer, req CloseRequest) error {
	return e.update(func(s *state) error { return s.close(issuer, req) })
}

func (s *state) close(issuer Issuer, req CloseRequest) error {
	g, found := s.grants[req.GrantID]
	_, scoped := s.scopes[scopeKey{issuer.stream(), g.receipt.Subscription}]
	if !found || !scoped ||
		issuer.Chain != g.receipt.Issuer.Chain || issuer.Node != g.receipt.Issuer.Node {
		return ErrScope
	}
	stream, err := s.authorize(issuer)
	if err != nil {
		return err
	}
	if err := matchIssuer(issuer, g.receipt.Issuer); err != nil {
		return err
	}
	if req.Key == "" || req.IfMatch == "" || req.Proof == "" {
		return ErrInvalid
	}
	if !stream.online {
		return ErrUnavailable
	}
	key := mutationKey{issuer, req.Key}
	if prior, exists := s.mutations[key]; exists {
		if prior.close != req {
			return ErrIdempotency
		}
		return nil
	}
	currentETag := g.receipt.ETag
	if g.closed {
		currentETag = grantETag(g.receipt.ID, g.receipt.Revision+1)
	}
	if currentETag != req.IfMatch {
		return ErrStale
	}
	if g.closed || !g.finalized() || g.stopRef != req.Proof || g.checkpoint.Cursor != req.FinalCursor || g.checkpoint.Consumed != req.FinalConsumed {
		return ErrConflict
	}
	g.closed = true
	s.grants[req.GrantID] = g
	s.mutations[key] = mutation{close: req}
	return nil
}

// Reconcile is owner-only; historical issuers and their replacements cannot
// close through the agent path. Even here retirement is not stop evidence.
func (e *Escrow) Reconcile(grantID string) error {
	return e.update(func(s *state) error {
		g, ok := s.grants[grantID]
		if !ok {
			return ErrScope
		}
		i := g.receipt.Issuer
		if s.current[i.Chain] == i || !g.finalized() {
			return ErrConflict
		}
		g.closed = true
		s.grants[grantID] = g
		return nil
	})
}

func (g grantState) finalized() bool { return g.stopRef != "" && g.stopRef == g.checkpoint.Ref }

func grantETag(id string, revision uint64) string { return fmt.Sprintf(`"%s-r%d"`, id, revision) }
