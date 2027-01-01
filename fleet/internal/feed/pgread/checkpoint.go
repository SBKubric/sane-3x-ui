package pgread

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"reflect"
	"strconv"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// Durable owner checkpoint: operator-only authority metadata, version 1. It
// holds no caller, clock, liveness or offline flag, fragment, raw config,
// credential, key, bearer value or bearer digest. The only digest it carries is
// each accepted ACK's profile runtime digest, which is required there and is not
// a bearer credential digest. Times are exact decimal nanoseconds and must be
// canonical UTC without a monotonic reading; they are rejected, never normalized.
const (
	checkpointVersion = 1
	maxCheckpointSize = 4 << 20
)

// The conversion-compatible wire structs below mirror the feed types field for
// field (same names, types and order) so a new upstream field fails to compile
// instead of being silently dropped.
type ckScope struct {
	SubscriptionID string `json:"subscription_id"`
	ProfileID      string `json:"profile_id"`
	ChainID        string `json:"chain_id"`
	Protocol       string `json:"protocol"`
	Role           string `json:"role"`
}

type ckFence struct {
	NodeID               string `json:"node_id"`
	AssignmentID         string `json:"assignment_id"`
	AssignmentGeneration string `json:"assignment_generation"`
	AgentIncarnation     string `json:"agent_incarnation"`
	OperationID          string `json:"operation_id"`
	DesiredRevision      string `json:"desired_revision"`
	DocumentRevision     string `json:"document_revision"`
	TopologyRevision     string `json:"topology_revision"`
	ProfileGeneration    string `json:"profile_generation"`
	EntitlementRevision  string `json:"entitlement_revision"`
	RevocationRevision   string `json:"revocation_revision"`
}

type ckUsage struct {
	UpBytes    string `json:"up_bytes"`
	DownBytes  string `json:"down_bytes"`
	Reason     string `json:"reason"`
	ObservedAt string `json:"observed_at"`
}

type ckHeader struct {
	QuotaBytes        string  `json:"quota_bytes"`
	PendingDurationMs string  `json:"pending_duration_ms"`
	ExpiresAt         *string `json:"expires_at"`
	Usage             ckUsage `json:"usage"`
}

type ckReceipt struct {
	AccountID          string   `json:"account_id"`
	SubscriptionID     string   `json:"subscription_id"`
	Revision           string   `json:"revision"`
	Representation     string   `json:"representation"`
	AuthorityWatermark string   `json:"authority_watermark"`
	BearerRevision     string   `json:"bearer_revision"`
	AsOf               string   `json:"as_of"`
	ValidUntil         string   `json:"valid_until"`
	Header             ckHeader `json:"header"`
}

type ckEntitlement struct {
	SubscriptionID      string   `json:"subscription_id"`
	EntitlementRevision string   `json:"entitlement_revision"`
	QuotaBytes          string   `json:"quota_bytes"`
	PendingDurationMs   string   `json:"pending_duration_ms"`
	Enabled             bool     `json:"enabled"`
	DisableReasons      []string `json:"disable_reasons"`
	ExpiresAt           *string  `json:"expires_at"`
}

type ckAck struct {
	Scope         ckScope `json:"scope"`
	Fence         ckFence `json:"fence"`
	ConfigRef     string  `json:"config_ref"`
	RuntimeDigest string  `json:"runtime_digest"`
	VerifiedAt    string  `json:"verified_at"`
}

type ckProbe struct {
	Ack               ckAck  `json:"ack"`
	PublicEntryRef    string `json:"public_entry_ref"`
	PublishedRevision string `json:"published_revision"`
	ObservedAt        string `json:"observed_at"`
	ValidUntil        string `json:"valid_until"`
}

type ckPath struct {
	Ingress           string   `json:"ingress"`
	EffectiveRevision string   `json:"effective_revision"`
	PublishedRevision string   `json:"published_revision"`
	PublicEntryRef    string   `json:"public_entry_ref"`
	Probe             *ckProbe `json:"probe"`
}

type ckProfile struct {
	Scope           ckScope `json:"scope"`
	Fence           ckFence `json:"fence"`
	ConfigRef       string  `json:"config_ref"`
	Kind            string  `json:"kind"`
	Access          string  `json:"access"`
	Availability    string  `json:"availability"`
	VerifiedCountry string  `json:"verified_country"`
	AcceptedAck     *ckAck  `json:"accepted_ack"`
	Path            ckPath  `json:"path"`
}

type ckBinding struct {
	Scope ckScope `json:"scope"`
	Fence ckFence `json:"fence"`
}

type ckReporter struct {
	Chain       string `json:"chain"`
	Incarnation string `json:"incarnation"`
	Node        string `json:"node"`
	Assignment  string `json:"assignment"`
	Generation  uint64 `json:"generation"`
	MinAck      uint64 `json:"min_ack"`
}

type ckCoverage struct {
	Subscription string       `json:"subscription"`
	Epoch        uint64       `json:"epoch"`
	VerifiedAt   string       `json:"verified_at"`
	ValidUntil   string       `json:"valid_until"`
	Reporters    []ckReporter `json:"reporters"`
}

type ckEnvelope struct {
	Version   int                  `json:"version"`
	Sequence  int64                `json:"sequence"`
	ObjectID  string               `json:"object_id"`
	Receipt   ckReceipt            `json:"receipt"`
	Authority ckEntitlement        `json:"entitlement"`
	Watermark string               `json:"current_authority_watermark"`
	Profiles  map[string]ckProfile `json:"profiles"`
	Bindings  map[string]ckBinding `json:"bindings"`
	Coverage  ckCoverage           `json:"coverage"`
}

// conv converts between domain and wire values; bad is sticky.
type conv struct{ bad bool }

// canonicalClock: the value is exactly what time.Unix(s, ns).UTC() yields (or
// the zero Time): UTC location and no monotonic reading.
func canonicalClock(v time.Time) bool {
	if v.IsZero() {
		return reflect.DeepEqual(v, time.Time{})
	}
	return v.Location() == time.UTC && reflect.DeepEqual(v, time.Unix(v.Unix(), int64(v.Nanosecond())).UTC())
}

func (c *conv) t(v time.Time) string {
	if !canonicalClock(v) {
		c.bad = true
		return ""
	}
	if v.IsZero() {
		return ""
	}
	s, ok := nsText(v)
	if !ok {
		c.bad = true
	}
	return s
}

func (c *conv) u(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if !validDecimal(s) {
		c.bad = true
		return time.Time{}
	}
	var sec, ns int64
	var err error
	if len(s) > 9 {
		sec, err = strconv.ParseInt(s[:len(s)-9], 10, 64)
		if err == nil {
			ns, err = strconv.ParseInt(s[len(s)-9:], 10, 64)
		}
	} else {
		ns, err = strconv.ParseInt(s, 10, 64)
	}
	if err != nil {
		c.bad = true
		return time.Time{}
	}
	v := time.Unix(sec, ns).UTC()
	if back, ok := nsText(v); !ok || back != s {
		c.bad = true
	}
	return v
}

func (c *conv) pt(p *time.Time) *string {
	if p == nil {
		return nil
	}
	if p.IsZero() {
		c.bad = true
	}
	s := c.t(*p)
	return &s
}

func (c *conv) up(s *string) *time.Time {
	if s == nil {
		return nil
	}
	if *s == "" {
		c.bad = true
	}
	v := c.u(*s)
	return &v
}

func (c *conv) header(h feed.Header) ckHeader {
	return ckHeader{h.QuotaBytes, h.PendingDurationMs, c.pt(h.ExpiresAt),
		ckUsage{h.Usage.UpBytes, h.Usage.DownBytes, h.Usage.Reason, c.t(h.Usage.ObservedAt)}}
}

func (c *conv) unheader(h ckHeader) feed.Header {
	return feed.Header{QuotaBytes: h.QuotaBytes, PendingDurationMs: h.PendingDurationMs, ExpiresAt: c.up(h.ExpiresAt),
		Usage: feed.Usage{UpBytes: h.Usage.UpBytes, DownBytes: h.Usage.DownBytes, Reason: h.Usage.Reason, ObservedAt: c.u(h.Usage.ObservedAt)}}
}

func (c *conv) ack(a feed.AcceptedAck) ckAck {
	return ckAck{ckScope(a.Scope), ckFence(a.Fence), a.ConfigRef, a.RuntimeDigest, c.t(a.VerifiedAt)}
}

func (c *conv) unack(a ckAck) feed.AcceptedAck {
	return feed.AcceptedAck{Scope: feed.Scope(a.Scope), Fence: feed.Fence(a.Fence), ConfigRef: a.ConfigRef,
		RuntimeDigest: a.RuntimeDigest, VerifiedAt: c.u(a.VerifiedAt)}
}

func (c *conv) profile(p feed.Profile) ckProfile {
	out := ckProfile{Scope: ckScope(p.Scope), Fence: ckFence(p.Fence), ConfigRef: p.ConfigRef, Kind: p.Kind, Access: p.Access,
		Availability: p.Availability, VerifiedCountry: p.VerifiedCountry,
		Path: ckPath{p.Path.Ingress, p.Path.EffectiveRevision, p.Path.PublishedRevision, p.Path.PublicEntryRef, nil}}
	if p.AcceptedAck != nil {
		a := c.ack(*p.AcceptedAck)
		out.AcceptedAck = &a
	}
	if pr := p.Path.Probe; pr != nil {
		out.Path.Probe = &ckProbe{c.ack(pr.Ack), pr.PublicEntryRef, pr.PublishedRevision, c.t(pr.ObservedAt), c.t(pr.ValidUntil)}
	}
	return out
}

func (c *conv) unprofile(p ckProfile) feed.Profile {
	out := feed.Profile{Scope: feed.Scope(p.Scope), Fence: feed.Fence(p.Fence), ConfigRef: p.ConfigRef, Kind: p.Kind, Access: p.Access,
		Availability: p.Availability, VerifiedCountry: p.VerifiedCountry,
		Path: feed.Path{Ingress: p.Path.Ingress, EffectiveRevision: p.Path.EffectiveRevision,
			PublishedRevision: p.Path.PublishedRevision, PublicEntryRef: p.Path.PublicEntryRef}}
	if p.AcceptedAck != nil {
		a := c.unack(*p.AcceptedAck)
		out.AcceptedAck = &a
	}
	if pr := p.Path.Probe; pr != nil {
		out.Path.Probe = &feed.Probe{Ack: c.unack(pr.Ack), PublicEntryRef: pr.PublicEntryRef,
			PublishedRevision: pr.PublishedRevision, ObservedAt: c.u(pr.ObservedAt), ValidUntil: c.u(pr.ValidUntil)}
	}
	return out
}

// toWire builds the canonical envelope from owned domain values.
func (c *conv) toWire(seq int64, objectID string, rc feed.Receipt, e feed.Entitlement, wm string,
	profiles map[string]feed.Profile, bindings map[string]feed.Binding, cov pgusage.Coverage) ckEnvelope {
	env := ckEnvelope{Version: checkpointVersion, Sequence: seq, ObjectID: objectID, Watermark: wm,
		Receipt: ckReceipt{rc.AccountID, rc.SubscriptionID, rc.Revision, rc.Representation, rc.AuthorityWatermark,
			rc.BearerRevision, c.t(rc.AsOf), c.t(rc.ValidUntil), c.header(rc.Header)},
		Authority: ckEntitlement{e.SubscriptionID, e.EntitlementRevision, e.QuotaBytes, e.PendingDurationMs, e.Enabled,
			append([]string(nil), e.DisableReasons...), c.pt(e.ExpiresAt)},
		Coverage: ckCoverage{Subscription: cov.Subscription, Epoch: cov.Epoch, VerifiedAt: c.t(cov.VerifiedAt), ValidUntil: c.t(cov.ValidUntil)}}
	if e.DisableReasons != nil && env.Authority.DisableReasons == nil {
		env.Authority.DisableReasons = []string{}
	}
	if profiles != nil {
		env.Profiles = make(map[string]ckProfile, len(profiles))
		for k, p := range profiles {
			env.Profiles[k] = c.profile(p)
		}
	}
	if bindings != nil {
		env.Bindings = make(map[string]ckBinding, len(bindings))
		for k, b := range bindings {
			env.Bindings[k] = ckBinding{ckScope(b.Scope), ckFence(b.Fence)}
		}
	}
	for _, r := range cov.Reporters {
		env.Coverage.Reporters = append(env.Coverage.Reporters,
			ckReporter{r.Chain, r.Incarnation, r.Node, r.Assignment, r.Generation, r.MinAck})
	}
	return env
}

// checkpointValid holds every semantic rule shared by encode and decode.
func checkpointValid(key delivery.ReadKey, seq int64, objectID string, rc feed.Receipt, e feed.Entitlement, wm string,
	profiles map[string]feed.Profile, bindings map[string]feed.Binding, cov pgusage.Coverage) bool {
	if seq <= 0 || !validScope(key) || key.AccountID == key.SubscriptionID || !validText(objectID) {
		return false
	}
	pk := handoff.PublicationKey{Scope: key, Revision: rc.Revision, ObjectID: objectID}
	if !validKey(pk) || cov.Epoch > math.MaxInt64 {
		return false
	}
	if _, ok := encode(UsageProof{ok: true, key: pk, receipt: rc, epoch: cov.Epoch}); !ok {
		return false
	}
	if wm != rc.AuthorityWatermark || !validRoster(cov.Reporters) || cov.Subscription != key.SubscriptionID {
		return false
	}
	if _, ok := nsText(cov.VerifiedAt); !ok {
		return false
	}
	if _, ok := nsText(cov.ValidUntil); !ok {
		return false
	}
	if !cov.VerifiedAt.Before(cov.ValidUntil) || cov.VerifiedAt.After(rc.AsOf) || cov.ValidUntil.Before(rc.ValidUntil) {
		return false
	}
	if e.SubscriptionID != key.SubscriptionID || !validDecimal(e.EntitlementRevision) ||
		(e.QuotaBytes != "" && !validDecimal(e.QuotaBytes)) || (e.PendingDurationMs != "" && !validDecimal(e.PendingDurationMs)) {
		return false
	}
	// Same rules as the receipt header: a non-empty pending duration is positive
	// and never coexists with an expiry.
	if p, ok := positive(e.PendingDurationMs); !ok || (p.ok && e.ExpiresAt != nil) {
		return false
	}
	if e.ExpiresAt != nil {
		if _, ok := nsText(*e.ExpiresAt); !ok {
			return false
		}
	}
	if profiles == nil || bindings == nil {
		return false
	}
	sub := key.SubscriptionID
	for id, p := range profiles {
		if !validText(id) || p.Scope.ProfileID != id || p.Scope.SubscriptionID != sub {
			return false
		}
		if a := p.AcceptedAck; a != nil && a.Scope.SubscriptionID != sub {
			return false
		}
		if pr := p.Path.Probe; pr != nil && pr.Ack.Scope.SubscriptionID != sub {
			return false
		}
	}
	for ref, b := range bindings {
		if !validText(ref) || b.Scope.SubscriptionID != sub {
			return false
		}
	}
	return true
}

// EncodeCheckpoint is trusted internal code for the independent operator
// writer and performs no write. The view must carry a matching current
// FEED_BEARER caller and an online (never offline-granted) context; none of
// Caller, Now, WriterOnline or offline flags is persisted. Every failure is
// nil and exactly feed.ErrUntrustedSnapshot.
func EncodeCheckpoint(view handoff.OwnerView, cov pgusage.Coverage, sequence int64) ([]byte, error) {
	a := view.Authority
	rc, c := a.Receipt, a.Caller
	if rc == nil || c == nil || c.Kind != "FEED_BEARER" || !c.CredentialCurrent || c.AccountID != rc.AccountID ||
		c.SubscriptionID != rc.SubscriptionID || c.BearerRevision != rc.BearerRevision ||
		!a.Context.WriterOnline || a.Context.OfflineEntitlementConfirmed {
		return nil, feed.ErrUntrustedSnapshot
	}
	key := delivery.ReadKey{AccountID: rc.AccountID, SubscriptionID: rc.SubscriptionID,
		BearerRevision: rc.BearerRevision, Representation: rc.Representation}
	if !checkpointValid(key, sequence, view.ObjectID, *rc, a.Entitlement, a.Context.CurrentAuthorityWatermark,
		a.Profiles, a.Bindings, cov) {
		return nil, feed.ErrUntrustedSnapshot
	}
	var cv conv
	env := cv.toWire(sequence, view.ObjectID, *rc, a.Entitlement, a.Context.CurrentAuthorityWatermark, a.Profiles, a.Bindings, cov)
	if cv.bad {
		return nil, feed.ErrUntrustedSnapshot
	}
	raw, err := json.Marshal(env)
	if err != nil || len(raw) == 0 || len(raw) > maxCheckpointSize {
		return nil, feed.ErrUntrustedSnapshot
	}
	// Lossless: the bytes must decode to exactly the wire form that was encoded.
	got, gotCov, err := decodeCheckpoint(raw, key, sequence)
	if err != nil || got.Authority.Receipt == nil {
		return nil, feed.ErrUntrustedSnapshot
	}
	var cv2 conv
	ga := got.Authority
	back := cv2.toWire(sequence, got.ObjectID, *ga.Receipt, ga.Entitlement, ga.Context.CurrentAuthorityWatermark,
		ga.Profiles, ga.Bindings, gotCov)
	if cv2.bad || !reflect.DeepEqual(env, back) {
		return nil, feed.ErrUntrustedSnapshot
	}
	// Domain equality, including clock locations and nil/empty distinctions, of
	// every durable field; transient Caller, Now and flags are not compared.
	if got.ObjectID != view.ObjectID || !reflect.DeepEqual(*ga.Receipt, *rc) ||
		!reflect.DeepEqual(ga.Entitlement, a.Entitlement) ||
		ga.Context.CurrentAuthorityWatermark != a.Context.CurrentAuthorityWatermark ||
		!reflect.DeepEqual(ga.Profiles, a.Profiles) || !reflect.DeepEqual(ga.Bindings, a.Bindings) ||
		!reflect.DeepEqual(gotCov, cov) {
		return nil, feed.ErrUntrustedSnapshot
	}
	return raw, nil
}

// decodeCheckpoint authenticates nothing by itself: it only parses stored
// bytes for the exact scope and sequence. The result has a nil Caller and a
// Context holding only the watermark; the caller must add clock, liveness and
// caller status from independent checks. Every failure is zero outputs and
// exactly feed.ErrUntrustedSnapshot.
func decodeCheckpoint(raw []byte, key delivery.ReadKey, sequence int64) (handoff.OwnerView, pgusage.Coverage, error) {
	zero := func() (handoff.OwnerView, pgusage.Coverage, error) {
		return handoff.OwnerView{}, pgusage.Coverage{}, feed.ErrUntrustedSnapshot
	}
	if len(raw) == 0 || len(raw) > maxCheckpointSize || sequence <= 0 || !validScope(key) || key.AccountID == key.SubscriptionID {
		return zero()
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var env ckEnvelope
	if dec.Decode(&env) != nil || dec.Decode(&struct{}{}) != io.EOF {
		return zero()
	}
	if env.Version != checkpointVersion || env.Sequence != sequence || env.Profiles == nil || env.Bindings == nil {
		return zero()
	}

	var cv conv
	rw := env.Receipt
	rc := feed.Receipt{AccountID: rw.AccountID, SubscriptionID: rw.SubscriptionID, Revision: rw.Revision,
		Representation: rw.Representation, AuthorityWatermark: rw.AuthorityWatermark, BearerRevision: rw.BearerRevision,
		AsOf: cv.u(rw.AsOf), ValidUntil: cv.u(rw.ValidUntil), Header: cv.unheader(rw.Header)}
	ew := env.Authority
	ent := feed.Entitlement{SubscriptionID: ew.SubscriptionID, EntitlementRevision: ew.EntitlementRevision,
		QuotaBytes: ew.QuotaBytes, PendingDurationMs: ew.PendingDurationMs, Enabled: ew.Enabled, ExpiresAt: cv.up(ew.ExpiresAt)}
	if ew.DisableReasons != nil {
		ent.DisableReasons = append([]string{}, ew.DisableReasons...)
	}
	profiles := make(map[string]feed.Profile, len(env.Profiles))
	for k, p := range env.Profiles {
		profiles[k] = cv.unprofile(p)
	}
	bindings := make(map[string]feed.Binding, len(env.Bindings))
	for k, b := range env.Bindings {
		bindings[k] = feed.Binding{Scope: feed.Scope(b.Scope), Fence: feed.Fence(b.Fence)}
	}
	cw := env.Coverage
	cov := pgusage.Coverage{Subscription: cw.Subscription, Epoch: cw.Epoch,
		VerifiedAt: cv.u(cw.VerifiedAt), ValidUntil: cv.u(cw.ValidUntil)}
	for _, r := range cw.Reporters {
		cov.Reporters = append(cov.Reporters, pgusage.Reporter{Chain: r.Chain, Incarnation: r.Incarnation, Node: r.Node,
			Assignment: r.Assignment, Generation: r.Generation, MinAck: r.MinAck})
	}
	if cv.bad || !checkpointValid(key, sequence, env.ObjectID, rc, ent, env.Watermark, profiles, bindings, cov) {
		return zero()
	}

	// Canonical and lossless: rebuilding from the domain values must reproduce
	// the parsed wire value and the stored bytes exactly.
	var cv2 conv
	back := cv2.toWire(sequence, env.ObjectID, rc, ent, env.Watermark, profiles, bindings, cov)
	if cv2.bad || !reflect.DeepEqual(env, back) {
		return zero()
	}
	if again, err := json.Marshal(back); err != nil || !bytes.Equal(again, raw) {
		return zero()
	}
	view := handoff.OwnerView{ObjectID: env.ObjectID, Authority: feed.Authority{
		Receipt: &rc, Entitlement: ent, Profiles: profiles, Bindings: bindings,
		Context: feed.ReadContext{CurrentAuthorityWatermark: env.Watermark}}}
	return view, cov, nil
}
