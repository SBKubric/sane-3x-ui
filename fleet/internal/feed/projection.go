// Package feed selects usable entries from a protected CF snapshot. It does not
// decode wire documents, authenticate credentials, run probes or render feeds.
package feed

import (
	"errors"
	"regexp"
	"slices"
	"time"
)

var (
	ErrUnauthenticated   = errors.New("UNAUTHENTICATED")
	ErrScopeDenied       = errors.New("SCOPE_DENIED")
	ErrUntrustedSnapshot = errors.New("UNTRUSTED_SNAPSHOT")
	ErrUnavailable       = errors.New("UNAVAILABLE")
)

const offlineMaxAge = 30 * time.Minute

// These are in-process values, not JSON DTOs. The caller must validate the
// published contract shapes before adapting a CF candidate or CE owner values.
// An empty decimal denotes a nullable value, not numeric zero.
type Scope struct {
	SubscriptionID, ProfileID, ChainID, Protocol, Role string
}

type Usage struct {
	UpBytes, DownBytes, Reason string
	ObservedAt                 time.Time // zero means no observation
}

type Header struct {
	QuotaBytes, PendingDurationMs string
	ExpiresAt                     *time.Time // nil means no absolute expiry; non-nil zero is year 1
	Usage                         Usage
}

type Snapshot struct {
	SubscriptionID, Revision string
	AsOf, ValidUntil         time.Time
	Header                   Header
	Entries                  []Candidate
}

type Candidate struct {
	Scope                                           Scope
	Availability, PublishedRevision, PublicEntryRef string
	Descriptor                                      *Descriptor
}

type Descriptor struct {
	Scope     Scope
	ConfigRef string
}

// Receipt identifies the last acknowledged owner snapshot and its authorized
// representation. Absence means its origin or acknowledgement is unproven.
// Never derive a Receipt by copying the candidate's fields.
type Receipt struct {
	AccountID, SubscriptionID, Revision, Representation string
	AuthorityWatermark, BearerRevision                  string
	AsOf, ValidUntil                                    time.Time
	Header                                              Header
}

type Caller struct {
	Kind, AccountID, SubscriptionID, BearerRevision string
	CredentialCurrent                               bool
}

type Entitlement struct {
	SubscriptionID, EntitlementRevision, QuotaBytes, PendingDurationMs string
	Enabled                                                            bool
	DisableReasons                                                     []string
	ExpiresAt                                                          *time.Time // same presence semantics as Header.ExpiresAt
}

type ReadContext struct {
	Now                                       time.Time // zero means no trusted time
	CurrentAuthorityWatermark                 string    // independently resolved; empty means unknown
	WriterOnline, OfflineEntitlementConfirmed bool
}

// Authority is resolved separately from the candidate and rechecked for each
// read, including during writer loss. A read neither creates nor advances it.
// Profiles are indexed by stable CE profile ID; Bindings by non-authorizing CF
// config ref. The caller supplies one consistent owner view for the read.
type Authority struct {
	Caller      *Caller // nil when current caller authority cannot be established
	Receipt     *Receipt
	Entitlement Entitlement
	Context     ReadContext
	Profiles    map[string]Profile
	Bindings    map[string]Binding
}

// Fence is the owner identity for one real-local outcome. Assignment and profile
// generations remain separate, as do the owning revision scopes.
type Fence struct {
	NodeID, AssignmentID, AssignmentGeneration, AgentIncarnation, OperationID string
	DesiredRevision, DocumentRevision, TopologyRevision, ProfileGeneration    string
	EntitlementRevision, RevocationRevision                                   string
}

type Binding struct {
	Scope Scope
	Fence Fence
}

// AcceptedAck represents only a verified local ALLOW accepted by the owner from
// the negotiated CF descriptor variant, not a received body or a CE base ACK.
// The owner, not E08, must establish issued/current scope and desired/applied
// equality before creating this record.
type AcceptedAck struct {
	Scope                    Scope
	Fence                    Fence
	ConfigRef, RuntimeDigest string
	VerifiedAt               time.Time
}

type Probe struct {
	Ack                               AcceptedAck
	PublicEntryRef, PublishedRevision string
	ObservedAt, ValidUntil            time.Time
}

type Path struct {
	Ingress, EffectiveRevision, PublishedRevision, PublicEntryRef string
	Probe                                                         *Probe
}

type Profile struct {
	Scope                                                  Scope
	Fence                                                  Fence
	ConfigRef, Kind, Access, Availability, VerifiedCountry string
	AcceptedAck                                            *AcceptedAck
	Path                                                   Path
}

// Query is the server-side selection policy for an authorized feed
// representation. A country filter never falls back to another country.
type Query struct {
	Representation, Country string
	Protocols               []string
}

// Projection is an internal selection, not a public feed body. A successful
// selection always has one owner header and at least one usable entry.
type Projection struct {
	Header  Header
	Entries []Entry
}

type Entry struct {
	Scope                                        Scope
	configRef, publicEntryRef, publishedRevision string
}

// ProtectedRefs is for the future protected formatter adapter only. Resolve
// both refs against Scope and the publication revision again, never expose them
// as client metadata or treat either as authority.
func (e Entry) ProtectedRefs() (configRef, publicEntryRef, publishedRevision string) {
	return e.configRef, e.publicEntryRef, e.publishedRevision
}

// Project rechecks the owner and each candidate independently, in snapshot order.
// Untrusted roots return no header or entries. Unusable routes cannot mask a
// healthy sibling, and a trusted root with no usable routes is not a success.
func Project(s Snapshot, a Authority, q Query) (Projection, error) {
	if err := checkRoot(s, a, q); err != nil {
		return Projection{}, err
	}
	if ambiguous(s.Entries) {
		return Projection{}, ErrUntrustedSnapshot
	}

	var entries []Entry
	for _, c := range s.Entries {
		if c.Scope.SubscriptionID != s.SubscriptionID || !slices.Contains(q.Protocols, c.Scope.Protocol) {
			continue
		}
		p, ok := a.Profiles[c.Scope.ProfileID]
		if !ok || (q.Country != "" && q.Country != p.VerifiedCountry) || !eligible(c, p, a) {
			continue
		}
		entries = append(entries, Entry{c.Scope, c.Descriptor.ConfigRef, c.PublicEntryRef, c.PublishedRevision})
	}
	if len(entries) == 0 {
		return Projection{}, ErrUnavailable
	}
	// Keep the nullable deadline independent of owner inputs and other reads.
	header := a.Receipt.Header
	if header.ExpiresAt != nil {
		expiry := *header.ExpiresAt
		header.ExpiresAt = &expiry
	}
	return Projection{Header: header, Entries: entries}, nil
}

func checkRoot(s Snapshot, a Authority, q Query) error {
	caller, r, e, ctx := a.Caller, a.Receipt, a.Entitlement, a.Context
	if caller == nil {
		return ErrUntrustedSnapshot
	}
	if !caller.CredentialCurrent {
		return ErrUnauthenticated
	}
	if caller.Kind != "FEED_BEARER" {
		return ErrScopeDenied
	}
	if r == nil || ctx.Now.IsZero() || !decimal(ctx.CurrentAuthorityWatermark) || r.AuthorityWatermark != ctx.CurrentAuthorityWatermark {
		return ErrUntrustedSnapshot
	}
	if !id(caller.AccountID) || !id(caller.SubscriptionID) || caller.AccountID != r.AccountID || caller.SubscriptionID != r.SubscriptionID {
		return ErrScopeDenied
	}
	if e.SubscriptionID != r.SubscriptionID || !decimal(e.EntitlementRevision) {
		return ErrUntrustedSnapshot
	}
	if e.PendingDurationMs != "" && e.ExpiresAt != nil {
		return ErrUntrustedSnapshot
	}
	if !e.Enabled || len(e.DisableReasons) != 0 || e.QuotaBytes == "0" || (e.ExpiresAt != nil && !ctx.Now.Before(*e.ExpiresAt)) {
		return ErrScopeDenied
	}
	if s.SubscriptionID != r.SubscriptionID || !decimal(r.Revision) || s.Revision != r.Revision ||
		q.Representation == "" || q.Representation != r.Representation || !decimal(r.BearerRevision) || r.BearerRevision != caller.BearerRevision ||
		!s.AsOf.Equal(r.AsOf) || !s.ValidUntil.Equal(r.ValidUntil) || !sameHeader(s.Header, r.Header) ||
		s.Header.QuotaBytes != e.QuotaBytes || s.Header.PendingDurationMs != e.PendingDurationMs || !sameExpiry(s.Header.ExpiresAt, e.ExpiresAt) {
		return ErrUntrustedSnapshot
	}
	if !validHeader(r.Header, r.AsOf) || r.AsOf.IsZero() || ctx.Now.Before(r.AsOf) || !ctx.Now.Before(r.ValidUntil) {
		return ErrUntrustedSnapshot
	}
	if !ctx.WriterOnline && (!ctx.OfflineEntitlementConfirmed || e.PendingDurationMs != "" || !ctx.Now.Before(r.AsOf.Add(offlineMaxAge))) {
		return ErrUntrustedSnapshot
	}
	return nil
}

func sameHeader(x, y Header) bool {
	return x.QuotaBytes == y.QuotaBytes && x.PendingDurationMs == y.PendingDurationMs && sameExpiry(x.ExpiresAt, y.ExpiresAt) &&
		x.Usage.UpBytes == y.Usage.UpBytes && x.Usage.DownBytes == y.Usage.DownBytes && x.Usage.Reason == y.Usage.Reason &&
		x.Usage.ObservedAt.Equal(y.Usage.ObservedAt)
}

func sameExpiry(x, y *time.Time) bool {
	if x == nil || y == nil {
		return x == y
	}
	return x.Equal(*y)
}

func validHeader(h Header, asOf time.Time) bool {
	if h.QuotaBytes != "" && !decimal(h.QuotaBytes) {
		return false
	}
	if h.PendingDurationMs != "" && (!decimal(h.PendingDurationMs) || h.PendingDurationMs == "0" || h.ExpiresAt != nil) {
		return false
	}
	u := h.Usage
	switch u.Reason {
	case "":
		return decimal(u.UpBytes) && decimal(u.DownBytes) && !u.ObservedAt.IsZero() && !u.ObservedAt.After(asOf)
	case "STALE":
		return u.UpBytes == "" && u.DownBytes == "" && !u.ObservedAt.IsZero() && !u.ObservedAt.After(asOf)
	case "NOT_OBSERVED", "USAGE_GAP", "COLLECTOR_RESET":
		return u.UpBytes == "" && u.DownBytes == "" && u.ObservedAt.IsZero()
	default:
		return false
	}
}

func ambiguous(entries []Candidate) bool {
	ids := make(map[string]bool, len(entries))
	scopes := make(map[Scope]bool, len(entries))
	refs := make(map[string]bool, len(entries))
	for _, e := range entries {
		key := e.Scope
		key.ProfileID = ""
		if ids[e.Scope.ProfileID] || scopes[key] {
			return true
		}
		ids[e.Scope.ProfileID], scopes[key] = true, true
		if e.Descriptor != nil {
			ref := e.Descriptor.ConfigRef
			if refs[ref] {
				return true
			}
			refs[ref] = true
		}
	}
	return false
}

func eligible(c Candidate, p Profile, a Authority) bool {
	scope, d, ack := c.Scope, c.Descriptor, p.AcceptedAck
	if c.Availability != "AVAILABLE" || p.Availability != "AVAILABLE" || c.Scope != p.Scope ||
		p.Kind != "PROFILE" || p.Access != "ALLOW" || !validScope(scope) ||
		p.Fence.EntitlementRevision != a.Entitlement.EntitlementRevision || !validFence(p.Fence) ||
		d == nil || d.Scope != scope || !id(d.ConfigRef) || d.ConfigRef != p.ConfigRef || ack == nil {
		return false
	}
	binding, ok := a.Bindings[d.ConfigRef]
	if !ok || binding.Scope != scope || binding.Fence != p.Fence || ack.Scope != scope ||
		ack.ConfigRef != d.ConfigRef || ack.Fence != p.Fence || ack.RuntimeDigest == "" || ack.VerifiedAt.IsZero() {
		return false
	}
	path, probe, now := p.Path, p.Path.Probe, a.Context.Now
	return path.Ingress == "VERIFIED_PUBLIC_EDGE" && id(c.PublicEntryRef) && c.PublicEntryRef == path.PublicEntryRef &&
		decimal(c.PublishedRevision) && c.PublishedRevision == path.PublishedRevision && path.PublishedRevision == path.EffectiveRevision &&
		probe != nil && probe.PublicEntryRef == path.PublicEntryRef && probe.PublishedRevision == path.PublishedRevision &&
		sameAck(probe.Ack, *ack) && !probe.ObservedAt.Before(ack.VerifiedAt) && !probe.ObservedAt.After(now) && now.Before(probe.ValidUntil)
}

func sameAck(x, y AcceptedAck) bool {
	return x.Scope == y.Scope && x.Fence == y.Fence && x.ConfigRef == y.ConfigRef && x.RuntimeDigest == y.RuntimeDigest && x.VerifiedAt.Equal(y.VerifiedAt)
}

func validScope(s Scope) bool {
	return id(s.SubscriptionID) && id(s.ProfileID) && id(s.ChainID) &&
		(s.Protocol == "VLESS" || s.Protocol == "AWG" || s.Protocol == "WG") && (s.Role == "DEFAULT" || s.Role == "ROUTE")
}

func validFence(f Fence) bool {
	return id(f.NodeID) && id(f.AssignmentID) && id(f.AgentIncarnation) && id(f.OperationID) &&
		decimal(f.AssignmentGeneration) && decimal(f.ProfileGeneration) && decimal(f.DesiredRevision) &&
		decimal(f.DocumentRevision) && decimal(f.TopologyRevision) && decimal(f.EntitlementRevision) && decimal(f.RevocationRevision)
}

var canonicalID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func id(value string) bool { return canonicalID.MatchString(value) }

func decimal(value string) bool {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}
