//go:build fleet_descriptor_handoff

package descriptorhandoff_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"example.invalid/descriptor-handoff/fleet/internal/feed"
	"example.invalid/descriptor-handoff/managed/profile"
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
		base := j.start(t, p, j.fixtures.Capabilities[baseCase], "fixture-local-outcome-A")
		if got, err := base.adapter.Export(base.intent.Key); got != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrUnavailable) {
			t.Fatalf("base selection exported protected descriptor: %v", err)
		}
		if !reflect.DeepEqual(object(t, base.ack), object(t, source.ack)) {
			t.Fatal("negotiation changed the base CE ACK")
		}
		accepted, _, err := j.accept(t, p, base, base.ack)
		if err != nil || accepted != nil {
			t.Fatalf("base ACK should be accepted only as CE evidence: %v", err)
		}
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
		if _, err := a.adapter.Export(b.intent.Key); !errors.Is(err, profile.ErrScope) {
			t.Fatalf("E05 accepted sibling scope: %v", err)
		}
		j.reject(t, p, a, b.exported, errForeign)
		// Give Project A's genuine accepted ACK and descriptor, but a
		// separately resolved binding with a foreign full CE scope.
		binding := j.authority.Bindings[p.ConfigRef]
		binding.Scope = j.current("B").Scope
		j.authority.Bindings[p.ConfigRef] = binding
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
			// Update the independent binding too. It must not be a stale
			// binding, rather than the old ACK, that blocks A.
			j.authority.Bindings[p.ConfigRef] = feed.Binding{Scope: p.Scope, Fence: p.Fence}
			j.reject(t, p, a, a.exported, errStale)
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
		j.reject(t, p, a, a.exported, errStale)
		j.project(t, "B")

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
		if ack, err := a.adapter.Verify(deny.Key); err != nil || ack.EffectiveAccess != profile.Deny {
			t.Fatalf("local DENY not verified: %v", err)
		}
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
	Capabilities map[string]selection `json:"-"`
}

type issuedOperation struct {
	Scope  feed.Scope
	Fence  feed.Fence
	Access string
}

type joint struct {
	fixtures  fixtures
	issued    map[string]issuedOperation
	agents    map[string]agent
	authority feed.Authority
	snapshot  feed.Snapshot
}

func newJoint(t *testing.T) *joint {
	t.Helper()
	j := &joint{issued: make(map[string]issuedOperation), agents: make(map[string]agent)}
	f := &j.fixtures
	decode(t, contract(t, "cf/scenarios.golden.json"), f)
	var ct struct {
		DescriptorCases struct {
			Cases []struct {
				Name string
				selection
			}
		}
	}
	decode(t, contract(t, "ct/fixtures/negotiation.json"), &ct)
	f.Capabilities = make(map[string]selection)
	for _, c := range ct.DescriptorCases.Cases {
		f.Capabilities[c.Name] = c.selection
	}
	negotiated := f.Capabilities[f.Ack.CTCase]
	if !negotiated.Selected || f.Capabilities[baseCase] != (selection{Role: "REAL", AssignmentStatus: "ASSIGNED"}) {
		t.Fatal("missing expected trusted CT selection fixtures")
	}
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

	publisher := object(t, golden(t, "cf/wire.golden.json", "all-available"))
	var entries []map[string]json.RawMessage
	decode(t, publisher["entries"], &entries)
	var protectedEntries []map[string]json.RawMessage
	for _, label := range []string{"A", "B"} {
		r, ok := f.Feed.Profiles[label]
		if !ok || r.Scope.SubscriptionID != owner.SubscriptionID || r.Path.Probe == nil {
			t.Fatalf("missing scoped owner and independent EDGE fixtures for %s", label)
		}
		// Capture the original issued operation separately from mutable
		// current CE state, before running E05 or reading ACK bytes.
		j.issued[r.Fence.OperationID] = issuedOperation{r.Scope, r.Fence, r.Access}
		p := r.current()
		a := j.start(t, p, negotiated, "fixture-local-outcome-"+label)
		out, err := a.adapter.Export(a.intent.Key)
		if err != nil {
			t.Fatalf("E05 Export(%s): %v", label, err)
		}
		a.exported = encode(t, out)
		ceFields, cfFields := object(t, a.ack), object(t, a.exported)
		delete(cfFields, "profileDescriptor")
		if !reflect.DeepEqual(ceFields, cfFields) {
			t.Fatalf("E05 CF export %s is not its verified CE ACK plus the descriptor", label)
		}
		accepted, descriptor, err := j.accept(t, p, a, a.exported)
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
	decode(t, encode(t, publisher), &j.snapshot)
	return j
}

func (j *joint) current(label string) feed.Profile {
	return j.authority.Profiles[j.fixtures.Feed.Profiles[label].Scope.ProfileID]
}

func (j *joint) setCurrent(p feed.Profile) { j.authority.Profiles[p.Scope.ProfileID] = p }

func (j *joint) project(t *testing.T, want ...string) {
	t.Helper()
	got, err := feed.Project(j.snapshot, j.authority, feed.Query{Representation: representation, Protocols: []string{"VLESS"}})
	if err != nil || !reflect.DeepEqual(got.Header, j.fixtures.Feed.Owner.Header) || len(got.Entries) != len(want) {
		t.Fatalf("Project: want one owner header and %v, got %d entries, error %v", want, len(got.Entries), err)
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

func (j *joint) reject(t *testing.T, p feed.Profile, source agent, wire []byte, want error) {
	t.Helper()
	got, descriptor, err := j.accept(t, p, source, wire)
	if !errors.Is(err, want) || got != nil || descriptor != nil {
		t.Fatalf("test owner did not reject submitted ACK with %v: %v", want, err)
	}
}

var (
	errForeign = errors.New("outside fixture issuer scope")
	errStale   = errors.New("outside fixture current fence")
)

// accept is a fixture seam for the owner API absent from both slices. It
// resolves trusted inputs before adapting the decoded CF result to E08. It
// does not mutate owner state, negotiate CT or decide path eligibility.
func (j *joint) accept(t *testing.T, current feed.Profile, source agent, wire []byte) (*feed.AcceptedAck, json.RawMessage, error) {
	t.Helper()
	var body struct {
		profile.ProfileAck
		Descriptor json.RawMessage `json:"profileDescriptor"`
	}
	real := source.intent.Key.Real // Trusted synthetic producer identity, separate from the body.
	if real.Role != "REAL" || real.Status != "ASSIGNED" || real.NodeID != current.Fence.NodeID ||
		real.AssignmentID != current.Fence.AssignmentID || real.ChainID != current.Scope.ChainID {
		return nil, nil, errForeign
	}
	if source.selection.Selected {
		decodeClosed(t, wire, &body)
	} else {
		decodeClosed(t, wire, &body.ProfileAck)
	}
	issued, ok := j.issued[body.OperationID]
	if !ok || issued.Scope != current.Scope || body.ScopeID != current.Fence.AssignmentID ||
		body.ChainID != current.Scope.ChainID || body.ProfileID != current.Scope.ProfileID || body.SubscriptionID != current.Scope.SubscriptionID {
		return nil, nil, errForeign
	}
	var d profile.ProtectedDescriptor
	if body.Descriptor != nil {
		decodeClosed(t, body.Descriptor, &d)
		binding, ok := j.authority.Bindings[d.ConfigRef]
		if !source.selection.Selected || !ok || feedScope(d.Scope) != current.Scope || binding.Scope != current.Scope {
			return nil, nil, errForeign
		}
		if d.ConfigRef != current.ConfigRef || binding.Fence != current.Fence {
			return nil, nil, errStale
		}
	}
	f := issued.Fence // Node, entitlement and revoke revisions are not wire fields.
	if f != current.Fence || real.Generation != f.AssignmentGeneration || real.AgentIncarnation != f.AgentIncarnation || body.AgentIncarnation != f.AgentIncarnation ||
		body.DesiredGeneration != f.AssignmentGeneration || body.AppliedGeneration != f.AssignmentGeneration ||
		body.DesiredProfileGeneration != f.ProfileGeneration || body.AppliedProfileGeneration != f.ProfileGeneration ||
		body.DesiredRevision != f.DesiredRevision || body.DocumentRevision != f.DocumentRevision || body.TopologyRevision != f.TopologyRevision ||
		f.EntitlementRevision != j.authority.Entitlement.EntitlementRevision ||
		body.VerifiedAt.Before(j.fixtures.Ack.IssuedAt) || body.VerifiedAt.After(j.authority.Context.Now) || !j.authority.Context.Now.Before(j.fixtures.Ack.AckValidUntil) {
		return nil, nil, errStale
	}
	if body.Status != "APPLIED" || body.EffectiveAccess != profile.Allow || issued.Access != string(body.EffectiveAccess) ||
		current.Access != issued.Access || body.RuntimeDigest == "" {
		return nil, nil, errors.New("fixture requires verified current ALLOW")
	}
	if body.Descriptor == nil {
		return nil, nil, nil // A valid base CE ACK is not feed acceptance.
	}
	return &feed.AcceptedAck{Scope: feedScope(d.Scope), Fence: f, ConfigRef: d.ConfigRef,
		RuntimeDigest: body.RuntimeDigest, VerifiedAt: body.VerifiedAt}, body.Descriptor, nil
}

func feedScope(s profile.ProfileScope) feed.Scope {
	return feed.Scope{SubscriptionID: s.SubscriptionID, ProfileID: s.ProfileID, ChainID: s.ChainID, Protocol: s.Protocol, Role: s.Role}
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
	selection     selection
	runtime       *localRuntime
	ack, exported []byte
}

func (j *joint) start(t *testing.T, p feed.Profile, sel selection, digest string) agent {
	t.Helper()
	issued := j.issued[p.Fence.OperationID]
	key := profileKey(issued.Scope, issued.Fence, sel)
	ref := j.authority.Bindings[p.ConfigRef]
	binding := profile.ConfigBinding{Key: profileKey(ref.Scope, ref.Fence, sel), ConfigRef: p.ConfigRef}
	e := j.authority.Entitlement
	intent := profile.Intent{Key: key, Access: profile.Access(issued.Access), EntitlementSubscriptionID: e.SubscriptionID,
		Enabled: e.Enabled, Restricted: len(e.DisableReasons) != 0, QuotaBytes: e.QuotaBytes,
		Deferred: e.PendingDurationMs != "", IssuedAt: j.fixtures.Ack.IssuedAt, ValidUntil: j.fixtures.Ack.AckValidUntil}
	if expiry, ok := object(t, j.fixtures.Feed.Owner.Entitlement)["expiresAt"]; ok {
		// Preserve JSON null independently of either package's Go representation.
		decode(t, expiry, &intent.ExpiresAt)
	}
	runtime := &localRuntime{digest: digest}
	adapter, err := profile.NewAdapter(key.Real, key.Scope, sel.Selected, runtime, func() time.Time {
		return intent.IssuedAt.Add(time.Second) // Fixed local clock, not derived from the probe.
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Stage(intent, binding); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Apply(key); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Export(key); !errors.Is(err, profile.ErrNotReady) || runtime.active {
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
	return agent{adapter: adapter, selection: sel, intent: intent, runtime: runtime, ack: body}
}

// localRuntime provides only in-process evidence for the exact staged attempt.
// The independent Edge proof is loaded separately, never minted from this fake.
type localRuntime struct {
	staged, applied profile.Attempt
	access          profile.Access
	digest          string
	checked, active bool
}

func (r *localRuntime) Disable(real profile.RealScope, scope profile.ProfileScope) {
	if r.staged != (profile.Attempt{}) && (r.staged.Key.Real != real || r.staged.Key.Scope != scope) {
		panic("cross-slot disable")
	}
	*r = localRuntime{digest: r.digest}
}

func (r *localRuntime) StageDisabled(a profile.Attempt) error {
	if r.active || r.staged != (profile.Attempt{}) {
		return errors.New("expected cleared slot")
	}
	r.staged = a
	return nil
}

func (r *localRuntime) Apply(a profile.Attempt, in profile.Intent) error {
	if a != r.staged || a.Key != in.Key || r.active {
		return errors.New("expected exact disabled stage")
	}
	r.applied, r.access = a, in.Access
	return nil
}

func (r *localRuntime) Verify(a profile.Attempt) (profile.Outcome, error) {
	if a != r.applied || r.active {
		return profile.Outcome{}, errors.New("expected exact disabled apply")
	}
	r.checked = true
	return profile.Outcome{Attempt: r.applied, Access: r.access, EnforcementVerified: true, RuntimeDigest: r.digest}, nil
}

func (r *localRuntime) Activate(a profile.Attempt) error {
	if !r.checked || a != r.applied || r.access != profile.Allow || r.active {
		return errors.New("expected exact verified ALLOW")
	}
	r.active = true
	return nil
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

func decodeClosed(t *testing.T, b []byte, out any) {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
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
