package accounting

import "time"

// Event is a validated client-boundary sample. The caller must verify the
// observation time and source before submitting the batch. The simulator
// cannot authenticate ObservedAt and does not substitute central receipt time;
// for finite usage it checks the supplied sample time against the grant window.
// GrantID is absent for unlimited policy; zero deltas are real events.
type Event struct {
	Subscription, LocalCredential, GrantID string
	Seq, Epoch, Up, Down                   uint64
	ObservedAt                             time.Time
}

type Batch struct {
	Incarnation string
	FirstSeq    uint64
	Events      []Event
}

type eventKey struct {
	stream streamKey
	seq    uint64
}

// ApplyUsage returns the issuing stream's durable contiguous ACK, or no ACK
// on failure. Input events must not be modified during the call.
func (e *Escrow) ApplyUsage(issuer Issuer, batch Batch) (uint64, error) {
	return transact(e, func(s *state) (uint64, error) { return s.applyUsage(issuer, batch) })
}

func (s *state) applyUsage(issuer Issuer, batch Batch) (uint64, error) {
	stream, err := s.authorize(issuer)
	if err != nil {
		return 0, err
	}
	if batch.Incarnation == "" || batch.FirstSeq == 0 || len(batch.Events) == 0 {
		return 0, ErrInvalid
	}
	if batch.Incarnation != issuer.Incarnation {
		return 0, ErrStale
	}
	if !stream.online {
		return 0, ErrUnavailable
	}
	streamID := issuer.stream()
	seq := batch.FirstSeq
	for i, event := range batch.Events {
		event.ObservedAt = event.ObservedAt.UTC()
		if event.Seq == 0 || event.Subscription == "" || event.LocalCredential == "" || !usableTime(event.ObservedAt) {
			return 0, ErrInvalid
		}
		if event.Seq != seq {
			return 0, ErrConflict
		}
		key := credentialKey{streamID, event.LocalCredential}
		if s.credentials[key] != event.Subscription {
			return 0, ErrScope
		}
		if !s.bindings[bindingKey{key, event.Epoch}] {
			return 0, ErrStale
		}
		eventID := eventKey{streamID, seq}
		if seq <= stream.cursor {
			if prior, ok := s.events[eventID]; !ok || prior != event {
				return 0, ErrConflict
			}
		} else {
			if seq-stream.cursor != 1 {
				return 0, ErrConflict
			}
			if err := s.debit(issuer, event); err != nil {
				return 0, err
			}
			s.events[eventID] = event
			stream.cursor = seq
		}
		if i < len(batch.Events)-1 {
			seq, err = add(seq, 1)
			if err != nil {
				return 0, err
			}
		}
	}
	s.streams[streamID] = stream
	return stream.cursor, nil
}

func matchIssuer(authorized, original Issuer) error {
	if authorized.Chain != original.Chain || authorized.Node != original.Node {
		return ErrScope
	}
	if authorized != original {
		return ErrStale
	}
	return nil
}

func (s *state) debit(issuer Issuer, event Event) error {
	key := policyKey{event.Subscription, event.Epoch}
	b, exists := s.buckets[key]
	if !exists {
		return ErrStale
	}
	amount, err := add(event.Up, event.Down)
	if err != nil {
		return err
	}
	if b.quota.Unlimited {
		if event.GrantID != "" {
			return ErrConflict
		}
	} else {
		if event.GrantID == "" {
			return ErrConflict
		}
		g, ok := s.grants[event.GrantID]
		if !ok || event.Subscription != g.receipt.Subscription {
			return ErrScope
		}
		if err := matchIssuer(issuer, g.receipt.Issuer); err != nil {
			return err
		}
		r := g.receipt
		if r.Epoch != event.Epoch {
			return ErrStale
		}
		if g.closed || g.checkpoint.Ref != "" || event.ObservedAt.Before(r.NotBefore) || !event.ObservedAt.Before(r.NotAfter) || amount > r.Amount-g.used {
			return ErrConflict
		}
		g.used += amount
		g.lastSeq = event.Seq
		s.grants[event.GrantID] = g
	}
	b.spent, err = add(b.spent, amount)
	if err != nil {
		return err
	}
	s.buckets[key] = b
	return nil
}
