package profileack_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/profileack"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

func TestPinnedDescriptorAck(t *testing.T) {
	e, want := evidence(t)
	wire := golden(t, "cf/wire.golden.json", "extended-allow-ack")
	got, err := profileack.Accept(wire, e)
	if err != nil || got == nil || *got != want {
		t.Fatalf("expected the exact accepted outcome, got error %v and receipt match %t", err, got != nil && *got == want)
	}
	clear(wire)
	e.Current = profileack.CurrentProfile{}
	delete(e.Bindings, want.ConfigRef)
	*e.LocalOutcome = profileack.VerifiedOutcome{}
	if *got != want {
		t.Fatal("accepted outcome depends on mutable inputs")
	}
}

func TestSubmittedOutcomeMustMatchVerifiedLocalOutcome(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"digest", "fixture-local-runtime-digest", "other-local-runtime-outcome"},
		{"verification time by one nanosecond", "2026-12-24T11:00:00Z", "2026-12-24T11:00:00.000000001Z"},
	} {
		for _, variant := range []struct {
			name     string
			extended bool
		}{{"CE", false}, {"CF", true}} {
			t.Run(tc.name+"/"+variant.name, func(t *testing.T) {
				e, _ := evidence(t)
				if !variant.extended {
					e.Negotiation = negotiation(t, baseCase, e.Assignment)
				}
				w := ackFor(t, variant.extended)
				if got, err := profileack.Accept(w, e); err != nil || (got != nil) != variant.extended {
					t.Fatalf("positive control failed before changing submitted outcome: %v", err)
				}
				reject(t, replace(t, w, tc.before, tc.after), e, profileack.ErrConflict)
			})
		}
	}
}

const selectedCase = "assigned-real-offered-supported-and-explicitly-enabled"
const baseCase = "assigned-real-without-opt-in-keeps-base-selection"

func evidence(t *testing.T) (profileack.Evidence, feed.AcceptedAck) {
	t.Helper()
	var fixture struct {
		ConfigBindings map[string]feed.Binding
		Ack            struct {
			CTCase                   string
			IssuedAt, AckValidUntil  time.Time
			Current                  profileack.CurrentProfile
			Entitlement              feed.Entitlement
			IssuedRevocationRevision string
			Issued                   struct {
				OperationID, AgentIncarnation, DesiredGeneration, DesiredProfileGeneration string
				DesiredRevision, DocumentRevision, TopologyRevision, EffectiveAccess       string
			}
			OperationTargets map[string]struct {
				Scope        feed.Scope
				AssignmentID string
			}
			Context struct {
				Authenticated bool
				Assignment    profileack.Assignment
				Now           time.Time
			}
			Path struct{ Probe feed.Probe }
		}
	}
	readFixture(t, "cf/scenarios.golden.json", &fixture)
	a := fixture.Ack
	if a.CTCase != selectedCase {
		t.Fatal("missing pinned CF descriptor policy")
	}
	op, target := a.Issued, a.OperationTargets[a.Issued.OperationID]
	// The canonical CF case has one issued config ref, provisioned in the
	// owner records, not read from either the submitted ACK or expected probe.
	issued := profileack.IssuedOperation{Scope: target.Scope, Access: op.EffectiveAccess,
		ConfigRef: a.Current.ConfigRef, IssuedAt: a.IssuedAt, ValidUntil: a.AckValidUntil,
		Fence: feed.Fence{NodeID: a.Context.Assignment.NodeID, AssignmentID: target.AssignmentID,
			AssignmentGeneration: op.DesiredGeneration, AgentIncarnation: op.AgentIncarnation, OperationID: op.OperationID,
			DesiredRevision: op.DesiredRevision, DocumentRevision: op.DocumentRevision, TopologyRevision: op.TopologyRevision,
			ProfileGeneration: op.DesiredProfileGeneration, RevocationRevision: a.IssuedRevocationRevision,
			EntitlementRevision: a.Entitlement.EntitlementRevision}}
	issuedOps := make(map[string]profileack.IssuedOperation, len(a.OperationTargets))
	for key, target := range a.OperationTargets {
		item := issued
		item.Scope, item.Fence.AssignmentID, item.Fence.OperationID = target.Scope, target.AssignmentID, key
		issuedOps[key] = item
	}
	// Independent test-local runtime result: scope/fence come from issuance;
	// the fake runtime's marker and clock are fixed separately from the wire.
	// The EDGE probe is only the expected receipt oracle, not acceptance input.
	local := &profileack.VerifiedOutcome{Scope: issued.Scope, Fence: issued.Fence, Access: "ALLOW",
		RuntimeDigest: "fixture-local-runtime-digest", VerifiedAt: a.IssuedAt.Add(time.Second)}
	return profileack.Evidence{Authenticated: a.Context.Authenticated, Assignment: a.Context.Assignment,
		Negotiation: negotiation(t, a.CTCase, a.Context.Assignment), Current: a.Current, Entitlement: a.Entitlement,
		Issued: issuedOps, Bindings: fixture.ConfigBindings,
		Now: a.Context.Now, LocalOutcome: local}, a.Path.Probe.Ack
}

func negotiation(t *testing.T, name string, assignment profileack.Assignment) profileack.Negotiation {
	t.Helper()
	var fixture struct {
		Cases []struct {
			Name     string
			Expected profileack.Selection
		}
		DescriptorCases struct {
			OfferOverrides profileack.Offer
			Cases          []struct {
				Name, Role, AssignmentStatus string
				Code                         string
				Selected                     bool
				OfferOverrides               profileack.Offer
			}
		}
	}
	readFixture(t, "ct/fixtures/negotiation.json", &fixture)
	var base profileack.Selection
	for _, c := range fixture.Cases {
		if c.Name == "common-selected-major-role-and-protocols" {
			base = c.Expected
		}
	}
	for _, c := range fixture.DescriptorCases.Cases {
		if c.Name != name {
			continue
		}
		assignment.Role, assignment.Status = c.Role, c.AssignmentStatus
		offer := fixture.DescriptorCases.OfferOverrides
		offer.ProtocolVersions, offer.Protocols = []string{base.ProtocolVersion}, base.Protocols
		if c.OfferOverrides.ProtocolVersions != nil {
			offer.ProtocolVersions = c.OfferOverrides.ProtocolVersions
		}
		if c.OfferOverrides.Capabilities != nil {
			offer.Capabilities = c.OfferOverrides.Capabilities
		}
		switch c.Code {
		case "UNSUPPORTED_PROTOCOL":
			return profileack.Negotiation{Assignment: assignment, Offer: offer, Rejection: profileack.ErrUnsupportedProtocol}
		case "ROLE_CAPABILITY_REQUIRED":
			return profileack.Negotiation{Assignment: assignment, Offer: offer, Rejection: profileack.ErrRoleCapabilityRequired}
		case "":
		default:
			t.Fatalf("unexpected pinned CT rejection %s", c.Code)
		}
		// Use the pinned oracle's descriptor decision and the assigned-REAL
		// capability set (same CT base requirements as EDGE with its role changed).
		base.Capabilities[0] = "ROLE_REAL"
		if c.Selected {
			base.Capabilities = append(base.Capabilities, "PROFILE_DESCRIPTOR_V1")
		}
		selection := profileack.Selection{ProtocolVersion: base.ProtocolVersion,
			Capabilities: slices.Clone(base.Capabilities), Protocols: slices.Clone(base.Protocols)}
		return profileack.Negotiation{Assignment: assignment, Offer: offer, Selection: selection, Decision: base}
	}
	t.Fatalf("missing pinned CT case %s", name)
	return profileack.Negotiation{}
}

func golden(t *testing.T, file, name string) []byte {
	t.Helper()
	var bundle struct{ Cases []struct{ Name, Wire string } }
	readFixture(t, file, &bundle)
	for _, c := range bundle.Cases {
		if c.Name == name && c.Wire != "" {
			return []byte(c.Wire)
		}
	}
	t.Fatalf("missing %s fixture %s", file, name)
	return nil
}

func readFixture(t *testing.T, name string, out any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "v1", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}
