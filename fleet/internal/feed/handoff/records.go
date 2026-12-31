package handoff

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

// Records is one request's independent, already-trusted view from a current
// owner transaction: the actual receipt/evidence, the actual acknowledged
// immutable publication, and separately prepared fragments. Nothing here is
// derived from the lookup; NewReadSet only checks that the parts agree.
//
// Missing lists the exact fragment bindings the same owner transaction
// confirmed absent. Fragments need not cover profiles already omitted by
// projection.
type Records struct {
	Scope       delivery.ReadKey
	Owner       OwnerView
	Publication Publication
	Fragments   []Fragment
	Missing     []FragmentKey
}

// ReadSet is an immutable, request-scoped implementation of OwnerSource,
// PublicationSource and FragmentSource. It is safe for concurrent readers and
// holds no shared state; the zero value rejects every read.
type ReadSet struct {
	scope     delivery.ReadKey
	authority feed.Authority
	objectID  string
	pub       Publication
	fragments map[FragmentKey]Fragment
	missing   map[FragmentKey]struct{}
	ready     bool
}

// invalidRecords carries only a fixed reason, never record data.
func invalidRecords(reason string) error {
	return fmt.Errorf("handoff: invalid records (%s): %w", reason, feed.ErrUntrustedSnapshot)
}

// NewReadSet validates cross-binding agreement and freezes all inputs. Full
// projection validation stays in the existing handler.
func NewReadSet(r Records) (*ReadSet, error) {
	sc := r.Scope
	if sc.AccountID == "" || sc.SubscriptionID == "" || sc.BearerRevision == "" || sc.Representation == "" {
		return nil, invalidRecords("scope")
	}
	if r.Owner.ObjectID == "" {
		return nil, invalidRecords("object")
	}
	rc := r.Owner.Authority.Receipt
	if rc == nil {
		return nil, invalidRecords("receipt")
	}
	if rc.AccountID != sc.AccountID || rc.SubscriptionID != sc.SubscriptionID ||
		rc.BearerRevision != sc.BearerRevision || rc.Representation != sc.Representation ||
		rc.Revision == "" {
		return nil, invalidRecords("receipt binding")
	}
	want := PublicationKey{Scope: sc, Revision: rc.Revision, ObjectID: r.Owner.ObjectID}
	if r.Publication.Key != want {
		return nil, invalidRecords("publication key")
	}
	if r.Publication.Snapshot.SubscriptionID != sc.SubscriptionID || r.Publication.Snapshot.Revision != want.Revision {
		return nil, invalidRecords("snapshot")
	}

	s := &ReadSet{
		scope:     sc,
		authority: freezeAuthority(r.Owner.Authority),
		objectID:  r.Owner.ObjectID,
		pub:       Publication{Key: want, Snapshot: freezeSnapshot(r.Publication.Snapshot)},
		fragments: make(map[FragmentKey]Fragment, len(r.Fragments)),
		missing:   make(map[FragmentKey]struct{}, len(r.Missing)),
		ready:     true,
	}
	for _, f := range r.Fragments {
		k, ok := normalizeBinding(f.Key, want, sc)
		if !ok || f.ClientEntry == "" {
			return nil, invalidRecords("fragment")
		}
		if _, dup := s.fragments[k]; dup {
			return nil, invalidRecords("duplicate fragment")
		}
		s.fragments[k] = Fragment{Key: k, ClientEntry: f.ClientEntry}
	}
	for _, m := range r.Missing {
		k, ok := normalizeBinding(m, want, sc)
		if !ok {
			return nil, invalidRecords("missing")
		}
		if _, dup := s.missing[k]; dup {
			return nil, invalidRecords("duplicate missing")
		}
		if _, conflict := s.fragments[k]; conflict {
			return nil, invalidRecords("fragment conflict")
		}
		s.missing[k] = struct{}{}
	}
	return s, nil
}

// normalizeBinding checks a stored fragment binding against the pinned
// publication and returns it with a UTC wall time and no monotonic reading.
func normalizeBinding(k FragmentKey, pub PublicationKey, sc delivery.ReadKey) (FragmentKey, bool) {
	if k.Publication != pub || k.Entry.Scope.SubscriptionID != sc.SubscriptionID ||
		k.Entry.Scope.ProfileID == "" || k.Entry.ConfigRef == "" ||
		k.Entry.ConfigFence == (feed.Fence{}) || k.RuntimeDigest == "" || k.VerifiedAt.IsZero() {
		return FragmentKey{}, false
	}
	k.VerifiedAt = utcKey(k.VerifiedAt)
	return k, true
}

func utcKey(t time.Time) time.Time { return t.UTC().Round(0) }

func (s *ReadSet) usable(ctx context.Context) bool {
	return s != nil && s.ready && ctx != nil && ctx.Err() == nil
}

var errReadRejected = errors.New("handoff: read rejected")

func rejected() error {
	return fmt.Errorf("%w: %w", errReadRejected, feed.ErrUntrustedSnapshot)
}

// ReadOwner returns a fresh frozen copy of the pinned owner view.
func (s *ReadSet) ReadOwner(ctx context.Context, key delivery.ReadKey) (OwnerView, error) {
	if !s.usable(ctx) || key != s.scope {
		return OwnerView{}, rejected()
	}
	return OwnerView{Authority: freezeAuthority(s.authority), ObjectID: s.objectID}, nil
}

// ReadAcknowledged returns a fresh frozen copy for exactly the pinned key.
func (s *ReadSet) ReadAcknowledged(ctx context.Context, key PublicationKey) (Publication, error) {
	if !s.usable(ctx) || key != s.pub.Key {
		return Publication{}, rejected()
	}
	return Publication{Key: s.pub.Key, Snapshot: freezeSnapshot(s.pub.Snapshot)}, nil
}

// ReadVerified returns the stored binding for an exact key. Only a key listed
// in Missing yields feed.ErrUnavailable with a zero Fragment; anything else
// unknown fails closed.
func (s *ReadSet) ReadVerified(ctx context.Context, key FragmentKey) (Fragment, error) {
	if !s.usable(ctx) {
		return Fragment{}, rejected()
	}
	key.VerifiedAt = utcKey(key.VerifiedAt)
	if f, ok := s.fragments[key]; ok {
		return f, nil
	}
	if _, ok := s.missing[key]; ok {
		return Fragment{}, feed.ErrUnavailable
	}
	return Fragment{}, rejected()
}
