//go:build fleet_descriptor_handoff

package descriptorhandoff_test

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/profileack"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/managed/profile"
)

func TestDescriptorHandoff(t *testing.T) {
	t.Run("two_independent_entries_offline", func(t *testing.T) {
		j := newJoint(t)
		j.project(t, "A", "B")
	})
	t.Run("ack_without_edge_probe", func(t *testing.T) {
		j := newJoint(t)
		p := j.current("A")
		p.Path.Probe = nil
		j.setCurrent(p)
		j.project(t, "B")
	})
	t.Run("A_probe_expired_B_retained", func(t *testing.T) {
		j := newJoint(t)
		p := j.current("A")
		probe := *p.Path.Probe
		probe.ValidUntil = j.authority.Context.Now
		p.Path.Probe = &probe
		j.setCurrent(p)
		j.project(t, "B")
	})
	t.Run("B_probe_cannot_verify_A", func(t *testing.T) {
		j := newJoint(t)
		p := j.current("A")
		p.Path.Probe = j.current("B").Path.Probe
		j.setCurrent(p)
		j.project(t, "B")
	})
	t.Run("same_edge_probe_for_different_local_outcome", func(t *testing.T) {
		j := newJoint(t)
		p := j.current("A")
		probe := *p.Path.Probe
		probe.Ack.RuntimeDigest = "fixture-prior-outcome"
		p.Path.Probe = &probe
		j.setCurrent(p)
		j.project(t, "B")
	})
	t.Run("publisher_receipt_required", func(t *testing.T) {
		j := newJoint(t)
		j.authority.Receipt = nil
		j.noProjection(t, "", feed.ErrUntrustedSnapshot)
	})
	t.Run("bare_CE_ACK_is_not_a_descriptor", func(t *testing.T) {
		j := newJoint(t)
		p, source := j.current("A"), j.agents["A"]
		ct := j.ct[baseCase]
		base := j.start(t, p, ct.selection, "fixture-local-outcome-A")
		if got, err := base.adapter.Export(base.intent.Key); got != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrUnavailable) {
			t.Fatalf("base selection exported protected descriptor: %v", err)
		}
		if !reflect.DeepEqual(object(t, base.ack), object(t, source.ack)) {
			t.Fatal("negotiation changed the base CE ACK")
		}
		e := j.evidence(p, ct, base.runtime.outcome)
		accepted, err := profileack.Accept(base.ack, e)
		if err != nil || accepted != nil {
			t.Fatalf("base ACK should be accepted only as CE evidence: %v", err)
		}
		e.LocalOutcome = source.runtime.outcome
		rejectACK(t, source.exported, e, profileack.ErrInvalidSyntax)
		// Retain the old trusted publisher snapshot, binding and independent
		// probe, so only missing descriptor-variant acceptance blocks A.
		p.AcceptedAck = accepted
		j.setCurrent(p)
		j.project(t, "B")
		j.noProjection(t, p.VerifiedCountry, feed.ErrUnavailable)
	})
	t.Run("wrong_scope_even_under_same_subscription", func(t *testing.T) {
		j := newJoint(t)
		p, a, b := j.current("A"), j.agents["A"], j.agents["B"]
		if got, err := a.adapter.Export(b.intent.Key); got != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrScope) {
			t.Fatalf("E05 accepted sibling scope: %v", err)
		}
		rejectACK(t, b.exported, j.descriptorEvidence(p, b.runtime.outcome), profileack.ErrScopeDenied)
		// Give Project A's genuine accepted ACK and descriptor, but a
		// separately resolved binding with a foreign full CE scope.
		binding := j.authority.Bindings[p.ConfigRef]
		binding.Scope = j.current("B").Scope
		j.authority.Bindings[p.ConfigRef] = binding
		rejectACK(t, a.exported, j.descriptorEvidence(p, a.runtime.outcome), profileack.ErrScopeDenied)
		j.project(t, "B")
	})
	for _, tc := range []struct {
		name   string
		change func(*feed.Fence)
	}{
		{"old_assignment_generation", func(f *feed.Fence) { f.AssignmentGeneration = "13" }},
		{"old_profile_generation", func(f *feed.Fence) { f.ProfileGeneration = "2" }},
		{"old_CE_ACK_same_CT_document", func(f *feed.Fence) { f.DesiredRevision = "22" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJoint(t)
			p, a := j.current("A"), j.agents["A"]
			tc.change(&p.Fence)
			j.setCurrent(p)
			// The current assigned REAL and CT record agree with the new
			// generation. The original issue and ACK still carry the old one.
			assignment := j.assignments[p.Scope.ProfileID]
			assignment.AssignmentGeneration = p.Fence.AssignmentGeneration
			j.assignments[p.Scope.ProfileID] = assignment
			// Update the independent binding too. It must not be a stale
			// binding, rather than the old ACK, that blocks A.
			j.authority.Bindings[p.ConfigRef] = feed.Binding{Scope: p.Scope, Fence: p.Fence}
			rejectACK(t, a.exported, j.descriptorEvidence(p, a.runtime.outcome), profileack.ErrStaleRevision)
			// The snapshot and formerly accepted evidence remain intact. E08
			// must independently fence them against current CE/CT authority.
			j.project(t, "B")
		})
	}
	t.Run("A_revoked_before_local_deny_ACK_B_retained", func(t *testing.T) {
		j := newJoint(t)
		p, a := j.current("A"), j.agents["A"]
		if !a.runtime.active {
			t.Fatal("control requires a still-active local ALLOW before owner revocation reaches E05")
		}
		p.Access = "DENY"
		j.setCurrent(p)
		j.project(t, "B") // DENY alone, even with still-matching last accepted evidence.
		p.Fence.DesiredRevision, p.Fence.ProfileGeneration, p.Fence.RevocationRevision = "22", "2", "12"
		j.setCurrent(p)
		rejectACK(t, a.exported, j.descriptorEvidence(p, a.runtime.outcome), profileack.ErrStaleRevision)
		j.project(t, "B")

		// Record a distinct owner-issued tombstone; keep the old ALLOW operation
		// as history. The actual verified DENY must not create feed evidence.
		p.Kind, p.ConfigRef = "TOMBSTONE", ""
		p.Fence.OperationID = "cf000000-0000-4000-8000-000000000081"
		j.issue(p, j.fixtures.Ack.AckValidUntil)
		j.setCurrent(p)
		deny := a.intent
		deny.Key, deny.Access, deny.Tombstone = profileKey(p.Scope, p.Fence, a.selection), profile.Deny, true
		if err := a.adapter.Stage(deny, profile.ConfigBinding{}); err != nil {
			t.Fatal(err)
		}
		if got, err := a.adapter.Export(a.intent.Key); got != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrStale) || a.runtime.active {
			t.Fatalf("staging tombstone did not fence the old local descriptor: %v", err)
		}
		if err := a.adapter.Apply(deny.Key); err != nil {
			t.Fatal(err)
		}
		ack, err := a.adapter.Verify(deny.Key)
		if err != nil || ack.EffectiveAccess != profile.Deny {
			t.Fatalf("local DENY not verified: %v", err)
		}
		wire := encode(t, ack)
		accepted, err := profileack.Accept(wire, j.descriptorEvidence(p, a.runtime.outcome))
		if err != nil || accepted != nil {
			t.Fatalf("DENY under CF negotiation must be accepted only as CE evidence: %v", err)
		}
		p.AcceptedAck = accepted
		j.setCurrent(p)
		base := j.evidence(p, j.ct[baseCase], a.runtime.outcome)
		if got, err := profileack.Accept(wire, base); err != nil || got != nil {
			t.Fatalf("base DENY must be accepted only as CE evidence: %v", err)
		}
		for _, variant := range outcomeMutations(t, wire, base.Now) {
			t.Run("base_DENY_"+variant.name, func(t *testing.T) {
				j.rejectA(t, variant.wire, base, profileack.ErrConflict)
			})
		}
		base.LocalOutcome = nil
		rejectACK(t, wire, base, profileack.ErrConflict)
		if got, err := a.adapter.Export(deny.Key); got != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrUnavailable) {
			t.Fatalf("verified DENY exported protected descriptor: %v", err)
		}
		j.project(t, "B")
	})
}

const (
	representation = "fixture-cf-v1"
	baseCase       = "assigned-real-without-opt-in-keeps-base-selection"
)

type selection struct {
	Role, AssignmentStatus string
	Selected               bool
}

type ctCase struct {
	selection
	offer            profileack.Offer
	stored, decision profileack.Selection
}

func negotiationFixtures(t *testing.T, descriptorCase string) map[string]ctCase {
	t.Helper()
	var ct struct {
		DescriptorCases struct {
			OfferOverrides profileack.Offer
			Cases          []struct {
				Name string
				selection
				OfferOverrides profileack.Offer
			}
		}
	}
	decode(t, contract(t, "ct/fixtures/negotiation.json"), &ct)
	goldenCases := make(map[string]selection)
	var baseCaps []string
	for _, c := range ct.DescriptorCases.Cases {
		goldenCases[c.Name] = c.selection
		if c.Name == "assigned-real-without-offer-keeps-base-selection" {
			baseCaps = c.OfferOverrides.Capabilities
		}
	}
	if goldenCases[descriptorCase] != (selection{"REAL", "ASSIGNED", true}) ||
		goldenCases[baseCase] != (selection{"REAL", "ASSIGNED", false}) || len(baseCaps) == 0 {
		t.Fatal("missing expected trusted CT selection fixtures")
	}
	// This offline offer covers several protocols; the feed uses only VLESS.
	// Stored selections are synthetic inputs separate from the pinned CT
	// decision and the ACK. No negotiation rules are implemented here.
	offer := profileack.Offer{ProtocolVersions: []string{"1"}, Protocols: []string{"VLESS", "AWG", "WG"},
		Capabilities: ct.DescriptorCases.OfferOverrides.Capabilities}
	baseStored := []string{"ROLE_REAL", "SCOPED_DESIRED", "APPLIED_ACK", "GENERATION_FENCE"}
	return map[string]ctCase{
		baseCase: {selection: goldenCases[baseCase], offer: offer,
			stored:   profileack.Selection{ProtocolVersion: "1", Protocols: []string{"VLESS", "AWG", "WG"}, Capabilities: baseStored},
			decision: profileack.Selection{ProtocolVersion: "1", Protocols: []string{"VLESS", "AWG", "WG"}, Capabilities: baseCaps}},
		descriptorCase: {selection: goldenCases[descriptorCase], offer: offer,
			stored:   profileack.Selection{ProtocolVersion: "1", Protocols: []string{"VLESS", "AWG", "WG"}, Capabilities: append(slices.Clone(baseStored), "PROFILE_DESCRIPTOR_V1")},
			decision: profileack.Selection{ProtocolVersion: "1", Protocols: []string{"VLESS", "AWG", "WG"}, Capabilities: slices.Clone(offer.Capabilities)}},
	}
}

type route struct {
	Scope                                                  feed.Scope
	Fence                                                  feed.Fence
	ConfigRef, Kind, Access, Availability, VerifiedCountry string
	Path                                                   feed.Path // Canonical separate fake EDGE observation, not an accepted ACK source.
}

func (r route) current() feed.Profile {
	return feed.Profile{Scope: r.Scope, Fence: r.Fence, ConfigRef: r.ConfigRef,
		Kind: r.Kind, Access: r.Access, Availability: r.Availability, VerifiedCountry: r.VerifiedCountry, Path: r.Path}
}

type fixtures struct {
	Bindings map[string]feed.Binding `json:"configBindings"`
	Ack      struct {
		CTCase                  string
		IssuedAt, AckValidUntil time.Time
	}
	Feed struct {
		Owner struct {
			feed.Receipt
			Entitlement json.RawMessage
		}
		Caller  feed.Caller
		Context struct {
			feed.ReadContext
			SourceTrusted bool
		}
		Profiles map[string]route // Intentionally does not decode fixture acceptedAck.
	}
}

type joint struct {
	fixtures    fixtures
	issued      map[string]profileack.IssuedOperation
	assignments map[string]profileack.Assignment
	ct          map[string]ctCase
	agents      map[string]agent
	authority   feed.Authority
	snapshot    feed.Snapshot
	wire        []byte // Publisher FeedSnapshot wire input for this joint (canonical unless a caller supplies its own).
}

type jointOptions struct {
	aACKValidUntil time.Time // Override only A's issued operation (zero keeps the fixture deadline).
}

func newJoint(t *testing.T) *joint {
	t.Helper()
	return newJointWith(t, jointOptions{})
}

func newJointWith(t *testing.T, opts jointOptions) *joint {
	t.Helper()
	return newJointFrom(t, opts, contract(t, "cf/scenarios.golden.json"), golden(t, "cf/wire.golden.json", "all-available"))
}

// newJointFrom runs the full existing issuance from the given scenario and
// publisher wire bytes. The canonical wrappers pass the unmodified goldens.
func newJointFrom(t *testing.T, opts jointOptions, scenario, wire []byte) *joint {
	t.Helper()
	j := loadJointFrom(t, scenario, wire)
	decode(t, encode(t, j.issueAndBuildCandidate(t, opts)), &j.snapshot)
	return j
}

func loadJoint(t *testing.T) *joint {
	t.Helper()
	return loadJointFrom(t, contract(t, "cf/scenarios.golden.json"), golden(t, "cf/wire.golden.json", "all-available"))
}

func loadJointFrom(t *testing.T, scenario, wire []byte) *joint {
	t.Helper()
	j := &joint{issued: make(map[string]profileack.IssuedOperation), assignments: make(map[string]profileack.Assignment),
		agents: make(map[string]agent), wire: wire}
	f := &j.fixtures
	decode(t, scenario, f)
	j.ct = negotiationFixtures(t, f.Ack.CTCase)
	owner := f.Feed.Owner
	owner.Representation = representation
	if !f.Feed.Context.SourceTrusted {
		t.Fatal("require an acknowledged snapshot from the fixture publisher")
	}
	ctx := f.Feed.Context.ReadContext
	ctx.WriterOnline = false // Read a still-valid last acknowledged snapshot with current owner evidence.
	var entitlement feed.Entitlement
	decode(t, owner.Entitlement, &entitlement)
	j.authority = feed.Authority{Receipt: &owner.Receipt, Caller: &f.Feed.Caller, Context: ctx,
		Entitlement: entitlement, Profiles: make(map[string]feed.Profile), Bindings: f.Bindings}
	return j
}

// issueAndBuildCandidate drives E05 and the real acceptor. Publication remains
// separate so the usage scenario can supply its acknowledged header afterward.
func (j *joint) issueAndBuildCandidate(t *testing.T, opts jointOptions) map[string]json.RawMessage {
	t.Helper()
	f := &j.fixtures
	negotiated := j.ct[f.Ack.CTCase]
	publisher := object(t, j.wire)
	var entries []map[string]json.RawMessage
	decode(t, publisher["entries"], &entries)
	var protectedEntries []map[string]json.RawMessage
	for _, label := range []string{"A", "B"} {
		r, ok := f.Feed.Profiles[label]
		if !ok || r.Scope.SubscriptionID != j.authority.Receipt.SubscriptionID || r.Path.Probe == nil {
			t.Fatalf("missing scoped owner and independent EDGE fixtures for %s", label)
		}
		// Capture the original issued operation separately from mutable
		// current CE state, before running E05 or reading ACK bytes.
		p := r.current()
		validUntil := f.Ack.AckValidUntil
		if label == "A" && !opts.aACKValidUntil.IsZero() {
			validUntil = opts.aACKValidUntil
		}
		j.issue(p, validUntil)
		j.assignments[r.Scope.ProfileID] = profileack.Assignment{NodeID: r.Fence.NodeID, ChainID: r.Scope.ChainID,
			AssignmentID: r.Fence.AssignmentID, AssignmentGeneration: r.Fence.AssignmentGeneration, AgentIncarnation: r.Fence.AgentIncarnation,
			Role: negotiated.Role, Status: negotiated.AssignmentStatus}
		a := j.start(t, p, negotiated.selection, "fixture-local-outcome-"+label)
		out, err := a.adapter.Export(a.intent.Key)
		if err != nil {
			t.Fatalf("E05 Export(%s): %v", label, err)
		}
		a.exported = encode(t, out)
		ceFields, cfFields := object(t, a.ack), object(t, a.exported)
		descriptor := cfFields["profileDescriptor"] // Publication candidate, never owner evidence.
		delete(cfFields, "profileDescriptor")
		if !reflect.DeepEqual(ceFields, cfFields) {
			t.Fatalf("E05 CF export %s is not its verified CE ACK plus the descriptor", label)
		}
		accepted, err := profileack.Accept(a.exported, j.descriptorEvidence(p, a.runtime.outcome))
		if err != nil || accepted == nil || len(descriptor) == 0 {
			t.Fatalf("CF owner could not accept current E05 export %s: %v", label, err)
		}
		p.AcceptedAck = accepted
		j.agents[label] = a
		j.setCurrent(p)

		// Independently published scope, ref and revision come from CF wire;
		// the descriptor that actually reaches E08 comes only from Export.
		for _, entry := range entries {
			var scope feed.Scope
			decode(t, entry["scope"], &scope)
			if scope != p.Scope {
				continue
			}
			var got, want any // Compare closed descriptor shape, including nested scope, ignoring member order.
			decode(t, descriptor, &got)
			decode(t, entry["descriptor"], &want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("E05 descriptor %s does not match canonical CF publication", label)
			}
			entry["descriptor"] = descriptor
			protectedEntries = append(protectedEntries, entry)
		}
	}
	if len(protectedEntries) != 2 || len(j.issued) != 2 || len(j.authority.Profiles) != 2 ||
		j.current("A").Scope.ChainID == j.current("B").Scope.ChainID || j.current("A").Fence.NodeID == j.current("B").Fence.NodeID ||
		j.current("A").ConfigRef == j.current("B").ConfigRef || j.current("A").Path.PublicEntryRef == j.current("B").Path.PublicEntryRef {
		t.Fatal("require exactly two independently assigned and published CF entries")
	}
	publisher["entries"] = encode(t, protectedEntries)
	return publisher
}

func (j *joint) current(label string) feed.Profile {
	return j.authority.Profiles[j.fixtures.Feed.Profiles[label].Scope.ProfileID]
}

func (j *joint) setCurrent(p feed.Profile) { j.authority.Profiles[p.Scope.ProfileID] = p }

func (j *joint) project(t *testing.T, want ...string) {
	t.Helper()
	j.projectWithHeader(t, j.fixtures.Feed.Owner.Header, want...)
}

func (j *joint) projectWithHeader(t *testing.T, header feed.Header, want ...string) {
	t.Helper()
	got, err := feed.Project(j.snapshot, j.authority, feed.Query{Representation: representation, Protocols: []string{"VLESS"}})
	if err != nil || !reflect.DeepEqual(got.Header, header) || len(got.Entries) != len(want) {
		t.Fatalf("Project: want owner header %+v and %v; got header %+v, %d entries, error %v", header, want, got.Header, len(got.Entries), err)
	}
	for i, label := range want {
		r := j.fixtures.Feed.Profiles[label]
		ref, edge, revision := got.Entries[i].ProtectedRefs()
		if got.Entries[i].Scope != r.Scope || ref != r.ConfigRef || edge != r.Path.PublicEntryRef || revision != r.Path.PublishedRevision {
			t.Fatalf("entry %d did not preserve %s's CE scope and protected CF refs", i, label)
		}
	}
}

func (j *joint) noProjection(t *testing.T, country string, want error) {
	t.Helper()
	got, err := feed.Project(j.snapshot, j.authority, feed.Query{Representation: representation, Protocols: []string{"VLESS"}, Country: country})
	if !errors.Is(err, want) || !reflect.DeepEqual(got, feed.Projection{}) {
		t.Fatalf("want %v and no header/entries, got %v and %d entries", want, err, len(got.Entries))
	}
}

func rejectACK(t *testing.T, wire []byte, e profileack.Evidence, want error) {
	t.Helper()
	got, err := profileack.Accept(wire, e)
	if got != nil || !errors.Is(err, want) {
		t.Fatalf("Accept: want %v and no receipt; got %v, has receipt=%t", want, err, got != nil)
	}
}

func (j *joint) issue(p feed.Profile, validUntil time.Time) {
	j.issued[p.Fence.OperationID] = profileack.IssuedOperation{Scope: p.Scope, Fence: p.Fence,
		Access: p.Access, ConfigRef: p.ConfigRef, IssuedAt: j.fixtures.Ack.IssuedAt, ValidUntil: validUntil}
}

// evidence adapts only synthetic owner inputs and the out-of-band observation
// for this submission. Neither the ACK nor the snapshot can populate it.
func (j *joint) evidence(p feed.Profile, ct ctCase, outcome *profileack.VerifiedOutcome) profileack.Evidence {
	a := j.assignments[p.Scope.ProfileID]
	return profileack.Evidence{Authenticated: true, Assignment: a,
		Negotiation: profileack.Negotiation{Assignment: a, Offer: ct.offer, Selection: ct.stored, Decision: ct.decision},
		Current:     profileack.CurrentProfile{Scope: p.Scope, Fence: p.Fence, Kind: p.Kind, Access: p.Access, ConfigRef: p.ConfigRef},
		Entitlement: j.authority.Entitlement, Issued: j.issued, Bindings: j.authority.Bindings,
		Now: j.authority.Context.Now, LocalOutcome: outcome}
}

func (j *joint) descriptorEvidence(p feed.Profile, outcome *profileack.VerifiedOutcome) profileack.Evidence {
	return j.evidence(p, j.ct[j.fixtures.Ack.CTCase], outcome)
}

func profileKey(s feed.Scope, f feed.Fence, sel selection) profile.Key {
	return profile.Key{Real: profile.RealScope{NodeID: f.NodeID, ChainID: s.ChainID, AssignmentID: f.AssignmentID,
		Generation: f.AssignmentGeneration, AgentIncarnation: f.AgentIncarnation, Role: sel.Role, Status: sel.AssignmentStatus},
		Scope:       profile.ProfileScope{ProfileID: s.ProfileID, SubscriptionID: s.SubscriptionID, ChainID: s.ChainID, Protocol: s.Protocol, Role: s.Role},
		OperationID: f.OperationID, DesiredRevision: f.DesiredRevision, DocumentRevision: f.DocumentRevision, TopologyRevision: f.TopologyRevision,
		ProfileGeneration: f.ProfileGeneration, EntitlementRevision: f.EntitlementRevision, RevocationRevision: f.RevocationRevision}
}

type agent struct {
	adapter       *profile.Adapter
	intent        profile.Intent
	binding       profile.ConfigBinding
	selection     selection
	runtime       *localRuntime
	ack, exported []byte
}

func (j *joint) start(t *testing.T, p feed.Profile, sel selection, digest string) agent {
	t.Helper()
	issued := j.issued[p.Fence.OperationID]
	key := profileKey(issued.Scope, issued.Fence, sel)
	ref := j.authority.Bindings[p.ConfigRef]
	binding := profile.ConfigBinding{Key: profileKey(ref.Scope, ref.Fence, sel), ConfigRef: issued.ConfigRef}
	e := j.authority.Entitlement
	intent := profile.Intent{Key: key, Access: profile.Access(issued.Access), EntitlementSubscriptionID: e.SubscriptionID,
		Enabled: e.Enabled, Restricted: len(e.DisableReasons) != 0, QuotaBytes: e.QuotaBytes,
		Deferred: e.PendingDurationMs != "", IssuedAt: issued.IssuedAt, ValidUntil: issued.ValidUntil}
	if expiry, ok := object(t, j.fixtures.Feed.Owner.Entitlement)["expiresAt"]; ok {
		// Preserve JSON null independently of either package's Go representation.
		decode(t, expiry, &intent.ExpiresAt)
	}
	verifiedClock := issued.IssuedAt.Add(time.Second)
	runtime := &localRuntime{digest: digest, issued: j.issued}
	adapter, err := profile.NewAdapter(key.Real, key.Scope, sel.Selected, runtime, func() time.Time { return verifiedClock })
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Stage(intent, binding); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Apply(key); err != nil {
		t.Fatal(err)
	}
	if got, err := adapter.Export(key); got != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrNotReady) || runtime.active || runtime.outcome != nil {
		t.Fatalf("E05 exposed the applied outcome before Verify: %v", err)
	}
	ack, err := adapter.Verify(key)
	if err != nil || !runtime.active || ack.EffectiveAccess != profile.Allow {
		t.Fatalf("E05 Verify did not activate and confirm ALLOW: %v", err)
	}
	body := encode(t, ack)
	if !slices.Equal(slices.Sorted(maps.Keys(object(t, body))), slices.Sorted(maps.Keys(object(t, golden(t, "ce/entitlement.golden.json", "real-profile-ack"))))) {
		t.Fatal("serialized ACK fields differ from closed CE golden")
	}
	return agent{adapter: adapter, selection: sel, intent: intent, binding: binding, runtime: runtime, ack: body}
}

// localRuntime captures the owner-issued scope/fence when staging, then records
// its own confirmed action with the local clock. No ACK, later owner intent,
// or EDGE observation is read for this proof.
type localRuntime struct {
	issued          map[string]profileack.IssuedOperation
	digest          string
	staged, applied profile.Attempt
	stagedOwner     profileack.IssuedOperation
	access          profile.Access
	outcome         *profileack.VerifiedOutcome
	checked, active bool
}

func (r *localRuntime) Disable(real profile.RealScope, scope profile.ProfileScope) {
	if r.staged != (profile.Attempt{}) && (r.staged.Key.Real != real || r.staged.Key.Scope != scope) {
		panic("cross-slot disable")
	}
	*r = localRuntime{digest: r.digest, issued: r.issued}
}

func (r *localRuntime) StageDisabled(a profile.Attempt) error {
	if r.active || r.staged != (profile.Attempt{}) {
		return errors.New("expected cleared slot")
	}
	owner, ok := r.issued[a.Key.OperationID]
	if !ok {
		return errors.New("test runtime lacks owner issue record for attempt")
	}
	r.staged, r.stagedOwner = a, owner
	return nil
}

func (r *localRuntime) Apply(a profile.Attempt, in profile.Intent) error {
	if a != r.staged || a.Key != in.Key || r.active {
		return errors.New("expected exact disabled stage")
	}
	r.applied, r.access = a, in.Access
	return nil
}

func (r *localRuntime) Verify(a profile.Attempt, now func() time.Time) (profile.Outcome, error) {
	if a != r.applied || r.active {
		return profile.Outcome{}, errors.New("expected exact disabled apply")
	}
	r.checked = true
	var at time.Time
	if r.access == profile.Deny {
		at = now() // Verified closed; DENY has no activation step.
		r.recordOutcome(at)
	}
	return r.confirmation(at), nil
}

func (r *localRuntime) Activate(a profile.Attempt, now func() time.Time) (profile.Outcome, error) {
	if !r.checked || a != r.applied || r.access != profile.Allow || r.active {
		return profile.Outcome{}, errors.New("expected exact verified ALLOW")
	}
	r.active = true
	at := now()
	r.recordOutcome(at)
	return r.confirmation(at), nil
}

func (r *localRuntime) confirmation(at time.Time) profile.Outcome {
	return profile.Outcome{Attempt: r.applied, Access: r.access, EnforcementVerified: true, RuntimeDigest: r.digest, VerifiedAt: at}
}

func (r *localRuntime) recordOutcome(at time.Time) {
	r.outcome = &profileack.VerifiedOutcome{Scope: r.stagedOwner.Scope, Fence: r.stagedOwner.Fence,
		Access: string(r.access), RuntimeDigest: r.digest, VerifiedAt: at}
}

func contract(t *testing.T, name string) []byte {
	t.Helper()
	root := os.Getenv("HANDOFF_CONTRACTS_V1")
	if root == "" {
		t.Fatal("run via run.sh to locate canonical contracts")
	}
	b, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func golden(t *testing.T, file, name string) []byte {
	t.Helper()
	var bundle struct {
		Cases []struct{ Name, Wire string }
	}
	decode(t, contract(t, file), &bundle)
	for _, c := range bundle.Cases {
		if c.Name == name && c.Wire != "" {
			return []byte(c.Wire)
		}
	}
	t.Fatalf("missing canonical %s case %s", file, name)
	return nil
}

func object(t *testing.T, b []byte) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	decode(t, b, &out)
	return out
}

func decode(t *testing.T, b []byte, out any) {
	t.Helper()
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
