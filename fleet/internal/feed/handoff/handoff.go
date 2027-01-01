// Package handoff binds independently owned E05/CE evidence, an acknowledged
// publication, and protected client fragments to the existing E08 HTTP handler.
// It does not accept ACKs, issue credentials, or publish a snapshot.
package handoff

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery/vlesslist"
)

// JSONRepresentation is the reserved representation of the opt-in /json/ feed.
const JSONRepresentation = "managed-json-v1"

// OwnerSource resolves one authoritative read for the authenticated key. Its
// receipt, current CE policy, profile bindings and independent EDGE evidence
// must not come from the snapshot or an earlier delivery. Profiles carry the
// persisted result of profileack.Accept (nil when no CF receipt was accepted).
type OwnerSource interface {
	ReadOwner(context.Context, delivery.ReadKey) (OwnerView, error)
}

type OwnerView struct {
	Authority feed.Authority
	// ObjectID identifies the exact immutable object in the owner's confirmed
	// publication record. It is not a field of the CF payload or a bearer.
	ObjectID string
}

// PublicationKey pins the exact acknowledged object in an authorized view.
// Scope comes from the independently authenticated request and server policy.
type PublicationKey struct {
	Scope              delivery.ReadKey
	Revision, ObjectID string
}

type Publication struct {
	Key      PublicationKey
	Snapshot feed.Snapshot
}

// PublicationSource retrieves a shape-validated body from the acknowledged
// immutable record. The returned key comes from that actual record: copying
// lookup arguments or reading root fields of a candidate is not provenance.
type PublicationSource interface {
	ReadAcknowledged(context.Context, PublicationKey) (Publication, error)
}

// FragmentKey binds prepared material to the same immutable publication, the
// full protected render scope, and the actual accepted local outcome.
type FragmentKey struct {
	Publication   PublicationKey
	Entry         delivery.RenderKey
	RuntimeDigest string
	VerifiedAt    time.Time
}

type Fragment struct {
	Key         FragmentKey
	ClientEntry string
}

// FragmentSource retrieves previously prepared, client-safe material from the
// protected provisioned binding. Its returned key is the stored binding, not
// an echo of the lookup or a result reconstructed from a candidate. It must not
// export real/bridge addresses or service metadata, issue, probe, or fall back.
// Only a confirmed absence for the exact FragmentKey returns the exact
// feed.ErrUnavailable with a zero Fragment. Unverified or failed reads must
// report a different error, not the local-miss result.
type FragmentSource interface {
	ReadVerified(context.Context, FragmentKey) (Fragment, error)
}

// Config is server-owned. Sources must support concurrent requests and return
// stable results for the duration of a read/copy. The publication and fragment
// lookups address immutable records or fail; they never resolve a moving alias.
// Authenticator and Now retain delivery.Config's independent trust contracts.
type Config struct {
	Authenticator delivery.Authenticator
	Owner         OwnerSource
	Publication   PublicationSource
	Fragments     FragmentSource
	Query         feed.Query
	Now           func() time.Time
	EncodeBase64  bool
}

// New makes an unmounted handler. Only delivery controls authentication,
// projection, framing and commit. No protected read is shared between requests.
func New(c Config) http.Handler {
	c.Query.Protocols = slices.Clone(c.Query.Protocols)
	if c.Query.Representation == JSONRepresentation {
		return http.HandlerFunc(refuseNotFound)
	}
	return newHandler(c, func(dc delivery.Config) http.Handler { return vlesslist.New(dc, c.EncodeBase64) })
}

// newJSON is the explicit opt-in JSON framing; the representation is fixed by
// the caller, never chosen by the request.
func newJSON(c Config) http.Handler {
	c.Query.Protocols = slices.Clone(c.Query.Protocols)
	return newHandler(c, vlesslist.NewJSON)
}

func newHandler(c Config, build func(delivery.Config) http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read := requestRead{owner: c.Owner, publications: c.Publication, fragments: c.Fragments}
		build(delivery.Config{
			Authenticator: c.Authenticator, Now: c.Now, Query: c.Query,
			Authority: &read, Snapshot: &read, Resolver: &read,
		}).ServeHTTP(w, r)
	})
}

func refuseNotFound(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store, private")
	w.WriteHeader(http.StatusNotFound)
}

type requestRead struct {
	owner        OwnerSource
	publications PublicationSource
	fragments    FragmentSource
	key          PublicationKey
	profiles     map[string]feed.Profile
	acknowledged bool
}

func (r *requestRead) Authority(ctx context.Context, key delivery.ReadKey) (feed.Authority, error) {
	if r.owner == nil || r.key.ObjectID != "" {
		return feed.Authority{}, feed.ErrUntrustedSnapshot
	}
	view, err := r.owner.ReadOwner(ctx, key)
	if err != nil || view.ObjectID == "" || view.Authority.Receipt == nil || view.Authority.Receipt.Revision == "" {
		return feed.Authority{}, feed.ErrUntrustedSnapshot
	}
	a := freezeAuthority(view.Authority)
	r.key = PublicationKey{Scope: key, Revision: a.Receipt.Revision, ObjectID: view.ObjectID}
	r.profiles = a.Profiles
	return a, nil
}

func (r *requestRead) Snapshot(ctx context.Context, key delivery.ReadKey) (feed.Snapshot, error) {
	if r.publications == nil || r.key.ObjectID == "" || r.key.Scope != key || r.acknowledged {
		return feed.Snapshot{}, feed.ErrUntrustedSnapshot
	}
	p, err := r.publications.ReadAcknowledged(ctx, r.key)
	if err != nil || p.Key != r.key {
		return feed.Snapshot{}, feed.ErrUntrustedSnapshot
	}
	r.acknowledged = true
	return freezeSnapshot(p.Snapshot), nil
}

func (r *requestRead) Resolve(ctx context.Context, entry delivery.RenderKey) (delivery.ResolvedEntry, error) {
	if !r.acknowledged || r.fragments == nil {
		return delivery.ResolvedEntry{}, feed.ErrUnavailable
	}
	// Project has already checked the full scope/fence and the independently
	// observed EDGE path. Attach the outcome from that same pinned owner view,
	// not from the candidate or from a new read of current authority.
	ack := r.profiles[entry.Scope.ProfileID].AcceptedAck
	if ack == nil {
		return delivery.ResolvedEntry{}, feed.ErrUnavailable
	}
	key := FragmentKey{Publication: r.key, Entry: entry, RuntimeDigest: ack.RuntimeDigest, VerifiedAt: ack.VerifiedAt.UTC()}
	f, err := r.fragments.ReadVerified(ctx, key)
	if err == feed.ErrUnavailable && f == (Fragment{}) {
		return delivery.ResolvedEntry{}, delivery.ErrFragmentMissing
	}
	f.Key.VerifiedAt = f.Key.VerifiedAt.UTC()
	if err != nil || f.Key != key {
		return delivery.ResolvedEntry{}, feed.ErrUnavailable
	}
	return delivery.ResolvedEntry{Key: f.Key.Entry, ClientEntry: f.ClientEntry}, nil
}

func freezeAuthority(a feed.Authority) feed.Authority {
	// Delivery supplies independently established caller and clock.
	a.Caller, a.Context.Now = nil, time.Time{}
	a.Receipt = clonePtr(a.Receipt)
	a.Receipt.Header.ExpiresAt = clonePtr(a.Receipt.Header.ExpiresAt)
	a.Entitlement.ExpiresAt = clonePtr(a.Entitlement.ExpiresAt)
	a.Entitlement.DisableReasons = slices.Clone(a.Entitlement.DisableReasons)
	a.Bindings = maps.Clone(a.Bindings)
	a.Profiles = maps.Clone(a.Profiles)
	for id, p := range a.Profiles {
		p.AcceptedAck, p.Path.Probe = clonePtr(p.AcceptedAck), clonePtr(p.Path.Probe)
		a.Profiles[id] = p
	}
	return a
}

func freezeSnapshot(s feed.Snapshot) feed.Snapshot {
	s.Header.ExpiresAt = clonePtr(s.Header.ExpiresAt)
	s.Entries = slices.Clone(s.Entries)
	for i := range s.Entries {
		s.Entries[i].Descriptor = clonePtr(s.Entries[i].Descriptor)
	}
	return s
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	copy := *p
	return &copy
}
