package feed

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"reflect"
	"testing"
	"time"
)

// The scenario overlay is fixture machinery only. Production takes typed, already
// decoded snapshots and separately resolved owner evidence, never JSON or HTTP.
func fixture(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func decodeFixture(t *testing.T, in any, out any) {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}

func wireFixture(t *testing.T, bundle map[string]any, name string) map[string]any {
	t.Helper()
	var out map[string]any
	b, ok := bundle[name].(string)
	if !ok {
		t.Fatalf("missing wire example %q", name)
	}
	if err := json.Unmarshal([]byte(b), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

type fixtureState struct {
	Owner struct {
		Receipt
		Entitlement Entitlement
	}
	Caller   Caller
	Profiles map[string]Profile
	Context  struct {
		ReadContext
		SourceTrusted bool
		Protocols     []string
		Country       string
	}
}

func fixtureInputs(t *testing.T, state, bindings, snapshot map[string]any) (Snapshot, Authority, Query, map[string]Profile) {
	t.Helper()
	var fs fixtureState
	var s Snapshot
	var refs map[string]Binding
	decodeFixture(t, state, &fs)
	decodeFixture(t, snapshot, &s)
	decodeFixture(t, bindings, &refs)
	profiles := make(map[string]Profile, len(fs.Profiles))
	for _, p := range fs.Profiles {
		if _, ok := profiles[p.Scope.ProfileID]; ok {
			t.Fatal("ambiguous fixture profile map")
		}
		profiles[p.Scope.ProfileID] = p
	}
	const representation = "fixture-cf-v1"
	fs.Owner.Representation = representation
	var receipt *Receipt
	if fs.Context.SourceTrusted {
		receipt = &fs.Owner.Receipt
	}
	a := Authority{Caller: &fs.Caller, Receipt: receipt, Entitlement: fs.Owner.Entitlement,
		Context: fs.Context.ReadContext, Profiles: profiles, Bindings: refs}
	q := Query{Representation: representation, Protocols: fs.Context.Protocols, Country: fs.Context.Country}
	return s, a, q, fs.Profiles
}

func baseFixture(t *testing.T, data map[string]any) (Snapshot, Authority, Query, map[string]Profile) {
	t.Helper()
	return fixtureInputs(t, data["feed"].(map[string]any), data["configBindings"].(map[string]any),
		wireFixture(t, data["wire"].(map[string]any), "all-available"))
}

func TestTwoIndependentEntriesFromCF(t *testing.T) {
	data := fixture(t, "cf-feed")
	s, a, q, labels := baseFixture(t, data)
	got, err := Project(s, a, q)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Header, a.Receipt.Header) || len(got.Entries) != 2 {
		t.Fatal("want one owner header and two independent VLESS entries")
	}
	for i, label := range []string{"A", "B"} {
		want := labels[label]
		gotRef, gotEdge, gotRevision := got.Entries[i].ProtectedRefs()
		if got.Entries[i].Scope != want.Scope || gotRef != want.ConfigRef || gotEdge != want.Path.PublicEntryRef || gotRevision != want.Path.PublishedRevision {
			t.Fatalf("entry %s did not retain its scope and distinct protected refs", label)
		}
	}
}

func overlay(base, changes map[string]any) map[string]any {
	out := maps.Clone(base)
	for k, v := range changes {
		before, isObject := base[k].(map[string]any)
		if patch, ok := v.(map[string]any); ok && isObject {
			v = overlay(before, patch)
		}
		out[k] = v
	}
	return out
}

func TestCFReadScenarios(t *testing.T) {
	data := fixture(t, "cf-feed")
	state := data["feed"].(map[string]any)
	cases := state["cases"].([]any)
	if len(cases) != 60 || data["contractVersion"] != "1.0.0" {
		t.Fatal("unexpected CF v1 scenario bundle")
	}
	type mutation struct {
		Index int
		Set   map[string]any
	}
	type scenario struct {
		Name, SnapshotName                       string
		State, Snapshot, ReplaceHeader, Bindings map[string]any
		EntryMutations                           []mutation
		Expect                                   struct {
			Error   string
			Entries []string
		}
	}
	seen := make(map[string]bool)
	for _, raw := range cases {
		var tc scenario
		decodeFixture(t, raw, &tc)
		if tc.Name == "" || seen[tc.Name] {
			t.Fatal("missing or duplicate CF scenario name")
		}
		seen[tc.Name] = true
		t.Run(tc.Name, func(t *testing.T) {
			if tc.SnapshotName == "" {
				tc.SnapshotName = "all-available"
			}
			snapshot := overlay(wireFixture(t, data["wire"].(map[string]any), tc.SnapshotName), tc.Snapshot)
			current := overlay(state, tc.State)
			if tc.ReplaceHeader != nil {
				snapshot["header"] = tc.ReplaceHeader
				owner := maps.Clone(current["owner"].(map[string]any))
				owner["header"] = tc.ReplaceHeader
				entitlement := maps.Clone(owner["entitlement"].(map[string]any))
				delete(entitlement, "expiresAt")
				owner["entitlement"], current["owner"] = entitlement, owner
			}
			for _, m := range tc.EntryMutations {
				entries := snapshot["entries"].([]any)
				entries[m.Index] = overlay(entries[m.Index].(map[string]any), m.Set)
			}
			s, a, q, labels := fixtureInputs(t, current, overlay(data["configBindings"].(map[string]any), tc.Bindings), snapshot)
			got, err := Project(s, a, q)
			if tc.Expect.Error != "" {
				assertRejected(t, got, err, map[string]error{
					"UNAVAILABLE": ErrUnavailable, "UNTRUSTED_SNAPSHOT": ErrUntrustedSnapshot,
					"UNAUTHENTICATED": ErrUnauthenticated, "SCOPE_DENIED": ErrScopeDenied,
				}[tc.Expect.Error])
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Header, a.Receipt.Header) || len(got.Entries) != len(tc.Expect.Entries) {
				t.Fatalf("want one owner header and %d entries; got %d entries", len(tc.Expect.Entries), len(got.Entries))
			}
			for i, label := range tc.Expect.Entries {
				want, ok := labels[label]
				ref, edge, revision := got.Entries[i].ProtectedRefs()
				if !ok || got.Entries[i].Scope != want.Scope || ref != want.ConfigRef || edge != want.Path.PublicEntryRef || revision != want.Path.PublishedRevision {
					t.Fatalf("want approved entry %s at index %d", label, i)
				}
			}
		})
	}
}

func assertRejected(t *testing.T, got Projection, err, want error) {
	t.Helper()
	if want == nil || !errors.Is(err, want) || !reflect.DeepEqual(got, Projection{}) {
		t.Fatalf("want %v without header or entries, got %v with %d entries", want, err, len(got.Entries))
	}
}

func TestCutoffsDoNotSlideAndEarliestBoundWins(t *testing.T) {
	data := fixture(t, "cf-feed")
	cases := []struct {
		name      string
		configure func(*Snapshot, *Authority) time.Time
		want      error
	}{
		{"30 minutes", func(s *Snapshot, _ *Authority) time.Time { return s.AsOf.Add(30 * time.Minute) }, ErrUntrustedSnapshot},
		{"earlier validUntil", func(s *Snapshot, a *Authority) time.Time {
			s.ValidUntil = s.AsOf.Add(12 * time.Minute)
			a.Receipt.ValidUntil = s.ValidUntil
			return s.ValidUntil
		}, ErrUntrustedSnapshot},
		{"earlier absolute expiry", func(s *Snapshot, a *Authority) time.Time {
			deadline := s.AsOf.Add(12 * time.Minute)
			s.Header.ExpiresAt, a.Receipt.Header.ExpiresAt, a.Entitlement.ExpiresAt = &deadline, &deadline, &deadline
			return deadline
		}, ErrScopeDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, a, q, _ := baseFixture(t, data)
			a.Context.WriterOnline = false
			deadline := tc.configure(&s, &a)
			for _, now := range []time.Time{a.Context.Now, deadline.Add(-time.Nanosecond)} {
				a.Context.Now = now
				got, err := Project(s, a, q)
				if err != nil || len(got.Entries) != 2 {
					t.Fatalf("read just before cutoff: %v, %d entries", err, len(got.Entries))
				}
			}
			a.Context.Now = deadline
			got, err := Project(s, a, q)
			assertRejected(t, got, err, tc.want)
		})
	}
}

func TestExpiryPresenceAndValue(t *testing.T) {
	data := fixture(t, "cf-feed")
	const (
		unlimited = `{"expiresAt":null}`
		yearOne   = `{"expiresAt":"0001-01-01T00:00:00Z"}`
		future    = `{"expiresAt":"2026-12-24T11:20:00Z"}`
		later     = `{"expiresAt":"2026-12-24T11:21:00Z"}`
		deferred  = `{"pendingDurationMs":"3600000"}`
		conflict  = `{"pendingDurationMs":"3600000","expiresAt":"0001-01-01T00:00:00Z"}`
	)
	cases := []struct {
		name, snapshot, receipt, entitlement string
		want                                 error
	}{
		{"null has no absolute expiry", unlimited, unlimited, unlimited, nil},
		{"explicit year one is expired", yearOne, yearOne, yearOne, ErrScopeDenied},
		{"year one in receipt is not null", unlimited, yearOne, unlimited, ErrUntrustedSnapshot},
		{"year one in snapshot is not null", yearOne, unlimited, unlimited, ErrUntrustedSnapshot},
		{"matching future values", future, future, future, nil},
		{"different snapshot and receipt values", later, future, future, ErrUntrustedSnapshot},
		{"different header and entitlement values", future, future, later, ErrUntrustedSnapshot},
		{"deferred duration is not absolute expiry", deferred, deferred, deferred, nil},
		{"deferred header cannot carry year one", conflict, conflict, deferred, ErrUntrustedSnapshot},
		{"deferred entitlement cannot carry year one", deferred, deferred, conflict, ErrUntrustedSnapshot},
		{"conflicting expiry in all three inputs", conflict, conflict, conflict, ErrUntrustedSnapshot},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, a, q, _ := baseFixture(t, data)
			for _, input := range []struct {
				wire   string
				target any
			}{{tc.snapshot, &s.Header}, {tc.receipt, &a.Receipt.Header}, {tc.entitlement, &a.Entitlement}} {
				if err := json.Unmarshal([]byte(input.wire), input.target); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Project(s, a, q)
			if tc.want != nil {
				assertRejected(t, got, err, tc.want)
				return
			}
			if err != nil || len(got.Entries) != 2 || !reflect.DeepEqual(got.Header, a.Receipt.Header) {
				t.Fatalf("want owner header and two entries, got %v with %d entries", err, len(got.Entries))
			}
		})
	}
}

func TestProjectionExpiryDoesNotAliasInputsOrAnotherRead(t *testing.T) {
	s, a, q, _ := baseFixture(t, fixture(t, "cf-feed"))
	want := s.AsOf.Add(20 * time.Minute)
	// Sharing the timestamp between inputs is allowed; neither result may
	// keep that pointer or a pointer shared with another result.
	deadline := want
	s.Header.ExpiresAt, a.Receipt.Header.ExpiresAt, a.Entitlement.ExpiresAt = &deadline, &deadline, &deadline
	first, err := Project(s, a, q)
	if err != nil || first.Header.ExpiresAt == nil {
		t.Fatalf("expected first result with deadline: %v", err)
	}
	second, err := Project(s, a, q)
	if err != nil || second.Header.ExpiresAt == nil {
		t.Fatalf("expected second result with deadline: %v", err)
	}
	*first.Header.ExpiresAt = time.Time{}
	if !deadline.Equal(want) || !second.Header.ExpiresAt.Equal(want) {
		t.Fatal("mutating the first result changed owner evidence or the second result")
	}
	deadline = time.Time{}
	if !second.Header.ExpiresAt.Equal(want) {
		t.Fatal("changing the input expiry changed a returned result")
	}
}

func TestAssignmentDriftInALeavesCurrentB(t *testing.T) {
	data := fixture(t, "cf-feed")
	for _, tc := range []struct {
		name   string
		change func(*Fence)
	}{
		{"assignment ID", func(f *Fence) { f.AssignmentID = "cf000000-0000-4000-8000-000000000099" }},
		{"assignment generation", func(f *Fence) { f.AssignmentGeneration = "13" }},
		{"incarnation", func(f *Fence) { f.AgentIncarnation = "cf000000-0000-4000-8000-000000000099" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stage := range []string{"stale ACK", "stale probe"} {
				t.Run(stage, func(t *testing.T) {
					s, a, q, labels := baseFixture(t, data)
					p, b := labels["A"], labels["B"]
					tc.change(&p.Fence)
					binding := a.Bindings[p.ConfigRef]
					binding.Fence = p.Fence
					a.Bindings[p.ConfigRef] = binding
					if stage == "stale probe" {
						ack := *p.AcceptedAck
						ack.Fence = p.Fence
						p.AcceptedAck = &ack
					}
					a.Profiles[p.Scope.ProfileID] = p
					got, err := Project(s, a, q)
					if err != nil || len(got.Entries) != 1 || !reflect.DeepEqual(got.Header, a.Receipt.Header) {
						t.Fatalf("want owner header and B only, got %v with %d entries", err, len(got.Entries))
					}
					ref, edge, revision := got.Entries[0].ProtectedRefs()
					if got.Entries[0].Scope != b.Scope || ref != b.ConfigRef || edge != b.Path.PublicEntryRef || revision != b.Path.PublishedRevision {
						t.Fatal("result did not retain B's current scope and refs")
					}
				})
			}
		})
	}
}

func TestCFUnknownWireIsNotAnEmptySuccess(t *testing.T) {
	data := fixture(t, "cf-feed")
	state := data["feed"].(map[string]any)
	snapshot := wireFixture(t, data["wire"].(map[string]any), "unknown-with-no-renderable-references")
	current := overlay(state, map[string]any{"owner": map[string]any{
		"entitlement": map[string]any{"pendingDurationMs": "3600000"},
	}})
	current["owner"].(map[string]any)["header"] = snapshot["header"]
	delete(current["owner"].(map[string]any)["entitlement"].(map[string]any), "expiresAt")
	s, a, q, _ := fixtureInputs(t, current, data["configBindings"].(map[string]any), snapshot)
	got, err := Project(s, a, q)
	assertRejected(t, got, err, ErrUnavailable)
}

func TestProtectedRefsAndLocalEvidenceAreNotSerialized(t *testing.T) {
	s, a, q, labels := baseFixture(t, fixture(t, "cf-feed"))
	got, err := Project(s, a, q)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(got) // Accidental default encoding, not an E08 renderer.
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"A", "B"} {
		p := labels[label]
		for _, forbidden := range []string{p.Fence.NodeID, p.Fence.AssignmentID, p.Fence.OperationID,
			p.ConfigRef, p.Path.PublicEntryRef, p.AcceptedAck.RuntimeDigest} {
			if bytes.Contains(out, []byte(forbidden)) {
				t.Fatal("protected owner evidence leaked into default output")
			}
		}
	}
}

func TestMissingCallerAuthorityIsUntrustedRatherThanInvalidCredential(t *testing.T) {
	s, a, q, _ := baseFixture(t, fixture(t, "cf-feed"))
	a.Context.WriterOnline = false
	// No current resolution from the owner, not a known rejected bearer.
	a.Caller = nil
	got, err := Project(s, a, q)
	assertRejected(t, got, err, ErrUntrustedSnapshot)
}

func TestRepresentationIsBoundToReceipt(t *testing.T) {
	s, a, q, _ := baseFixture(t, fixture(t, "cf-feed"))
	q.Representation = "another-representation"
	got, err := Project(s, a, q)
	assertRejected(t, got, err, ErrUntrustedSnapshot)
}

func TestCFDescriptorExtendsCEAckAndBindsUsableProfile(t *testing.T) {
	data := fixture(t, "cf-feed")
	bundle := data["wire"].(map[string]any)
	base, extended := wireFixture(t, bundle, "ce-real-profile-ack"), wireFixture(t, bundle, "extended-allow-ack")
	var desc Descriptor
	decodeFixture(t, extended["profileDescriptor"], &desc)
	delete(extended, "profileDescriptor")
	if !reflect.DeepEqual(base, extended) {
		t.Fatal("CF fixture must be exactly the CE ACK plus the protected descriptor")
	}
	s, a, q, labels := baseFixture(t, data)
	p := labels["C"]
	ack := p.AcceptedAck
	f := p.Fence
	for key, want := range map[string]string{
		"status": "APPLIED", "effectiveAccess": "ALLOW",
		"subscriptionId": p.Scope.SubscriptionID, "profileId": p.Scope.ProfileID, "chainId": p.Scope.ChainID,
		"scopeId": f.AssignmentID, "agentIncarnation": f.AgentIncarnation, "operationId": f.OperationID,
		"desiredGeneration": f.AssignmentGeneration, "appliedGeneration": f.AssignmentGeneration,
		"desiredProfileGeneration": f.ProfileGeneration, "appliedProfileGeneration": f.ProfileGeneration,
		"desiredRevision": f.DesiredRevision, "documentRevision": f.DocumentRevision, "topologyRevision": f.TopologyRevision,
		"verifiedAt": ack.VerifiedAt.Format(time.RFC3339Nano), "runtimeDigest": ack.RuntimeDigest,
	} {
		if base[key] != want {
			t.Fatalf("accepted ACK fixture does not match %s from CE/CF wire", key)
		}
	}
	if desc.Scope != ack.Scope || desc.ConfigRef != ack.ConfigRef {
		t.Fatal("accepted ACK fixture does not carry the CF descriptor")
	}
	q.Protocols = []string{"AWG"}
	got, err := Project(s, a, q)
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Scope != p.Scope {
		t.Fatalf("expected the exact AWG profile from the fixture, got %v with %d entries", err, len(got.Entries))
	}
	// The CE base ACK alone cannot supply an accepted descriptor. A and B
	// remain available when this AWG scope has only a local apply receipt.
	p.AcceptedAck = nil
	a.Profiles[p.Scope.ProfileID] = p
	got, err = Project(s, a, q)
	assertRejected(t, got, err, ErrUnavailable)
	q.Protocols = []string{"VLESS"}
	got, err = Project(s, a, q)
	if err != nil || len(got.Entries) != 2 {
		t.Fatalf("missing AWG descriptor must not alter either VLESS entry: %v, %d entries", err, len(got.Entries))
	}
}
