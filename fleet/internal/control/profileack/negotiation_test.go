package profileack_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/profileack"
)

func TestPinnedCTHandoff(t *testing.T) {
	var fixture struct {
		Ack struct {
			CTHandoffCases []struct {
				CTCase        string
				AssignmentSet struct {
					Status, Role *string
				}
				Expect struct{ Bare, Extended string }
			}
		}
	}
	readFixture(t, "cf/scenarios.golden.json", &fixture)
	if len(fixture.Ack.CTHandoffCases) == 0 {
		t.Fatal("missing CT handoff cases")
	}
	errors := map[string]error{
		"INVALID_SYNTAX":           profileack.ErrInvalidSyntax,
		"SCOPE_DENIED":             profileack.ErrScopeDenied,
		"UNSUPPORTED_PROTOCOL":     profileack.ErrUnsupportedProtocol,
		"ROLE_CAPABILITY_REQUIRED": profileack.ErrRoleCapabilityRequired,
	}
	for _, c := range fixture.Ack.CTHandoffCases {
		t.Run(c.CTCase, func(t *testing.T) {
			e, want := evidence(t)
			e.Negotiation = negotiation(t, c.CTCase, e.Assignment)
			if c.AssignmentSet.Status != nil {
				e.Assignment.Status = *c.AssignmentSet.Status
			}
			if c.AssignmentSet.Role != nil {
				e.Assignment.Role = *c.AssignmentSet.Role
			}
			for _, extended := range []bool{false, true} {
				expect := c.Expect.Bare
				if extended {
					expect = c.Expect.Extended
				}
				wire := ackFor(t, extended)
				if expectedError, ok := errors[expect]; ok {
					reject(t, wire, e, expectedError)
					if expectedError != profileack.ErrInvalidSyntax {
						reject(t, nil, e, expectedError) // Trust checks run before decoding.
					}
					continue
				}
				got, err := profileack.Accept(wire, e)
				switch expect {
				case "ACK_ONLY":
					if err != nil || got != nil {
						t.Fatalf("expected valid CE outcome without receipt: %v", err)
					}
				case "PUBLICATION_ELIGIBLE":
					// The CF fixture's extra probe is deliberately not an input here.
					if err != nil || got == nil || *got != want {
						t.Fatalf("expected accepted descriptor outcome: %v", err)
					}
				default:
					t.Fatalf("unexpected fixture decision %s", expect)
				}
			}
		})
	}
}

func TestRejectMismatchedNegotiationBeforeDecode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*profileack.Negotiation)
	}{
		{"no negotiation", func(n *profileack.Negotiation) { *n = profileack.Negotiation{} }},
		{"no recorded selection", func(n *profileack.Negotiation) { n.Selection = profileack.Selection{} }},
		{"no owner decision", func(n *profileack.Negotiation) { n.Decision = profileack.Selection{} }},
		{"mismatched producer ID", func(n *profileack.Negotiation) { n.Assignment.NodeID = otherID }},
		{"old producer assignment generation", func(n *profileack.Negotiation) { n.Assignment.AssignmentGeneration = "1" }},
		{"old producer incarnation", func(n *profileack.Negotiation) { n.Assignment.AgentIncarnation = otherID }},
		{"genuine selection from wrong role", func(n *profileack.Negotiation) { n.Assignment.Role = "BRIDGE" }},
		{"genuine selection from wrong status", func(n *profileack.Negotiation) { n.Assignment.Status = "UNASSIGNED" }},
		{"descriptor token alone", func(n *profileack.Negotiation) { n.Selection.Capabilities = []string{"PROFILE_DESCRIPTOR_V1"} }},
		{"mismatched selected major", func(n *profileack.Negotiation) { n.Selection.ProtocolVersion = "2" }},
		{"duplicate selection", func(n *profileack.Negotiation) { n.Selection.Capabilities[4] = n.Selection.Capabilities[0] }},
		{"changed protocol set", func(n *profileack.Negotiation) { n.Selection.Protocols = []string{"AWG", "WG"} }},
		{"reordered selected protocols", func(n *profileack.Negotiation) {
			s := n.Selection.Protocols
			s[0], s[1] = s[1], s[0]
		}},
		{"reordered selected capabilities", func(n *profileack.Negotiation) {
			s := n.Selection.Capabilities
			s[0], s[1] = s[1], s[0]
		}},
		{"matching but duplicate capabilities", func(n *profileack.Negotiation) {
			n.Selection.Capabilities = append(n.Selection.Capabilities, "PROFILE_DESCRIPTOR_V1")
			n.Decision.Capabilities = slices.Clone(n.Selection.Capabilities)
		}},
		{"matching but duplicate protocols", func(n *profileack.Negotiation) {
			n.Selection.Protocols = append(n.Selection.Protocols, "AWG")
			n.Decision.Protocols = slices.Clone(n.Selection.Protocols)
		}},
		{"stored and expected descriptor absent from actual offer", func(n *profileack.Negotiation) {
			n.Offer.Capabilities = n.Offer.Capabilities[:len(n.Offer.Capabilities)-1]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := evidence(t)
			tc.change(&e.Negotiation)
			reject(t, nil, e, profileack.ErrScopeDenied)
		})
	}
	t.Run("well-formed selected extension contradicts actual base-only decision", func(t *testing.T) {
		e, _ := evidence(t)
		e.Negotiation.Decision = negotiation(t, baseCase, e.Assignment).Decision
		reject(t, nil, e, profileack.ErrScopeDenied)
	})
}

func TestCTRejectionIsExplicitAndBoundBeforeDecoding(t *testing.T) {
	e, _ := evidence(t)
	n := &e.Negotiation
	// In this CT policy VLESS, AWG and WG are required. The actual offer
	// covers this ACK's AWG, but lacks the other configured protocols.
	if !slices.Equal(n.Decision.Protocols, []string{"VLESS", "AWG", "WG"}) || e.Current.Scope.Protocol != "AWG" {
		t.Fatal("expected the configured CT protocol set and an AWG profile")
	}
	success := n.Selection
	n.Offer.Protocols = []string{"AWG"}
	n.Decision, n.Selection = profileack.Selection{}, profileack.Selection{}
	reject(t, nil, e, profileack.ErrScopeDenied) // Never infer a rejection from the offer.
	n.Rejection = profileack.ErrRoleCapabilityRequired
	reject(t, nil, e, profileack.ErrRoleCapabilityRequired)
	reject(t, ackFor(t, false), e, profileack.ErrRoleCapabilityRequired)
	reject(t, ackFor(t, true), e, profileack.ErrRoleCapabilityRequired)

	n.Selection = success
	reject(t, nil, e, profileack.ErrScopeDenied)
	n.Selection, n.Decision = profileack.Selection{}, success
	reject(t, nil, e, profileack.ErrScopeDenied)
	n.Decision = profileack.Selection{}
	for _, unknown := range []error{
		errors.New("ROLE_CAPABILITY_REQUIRED"),
		fmt.Errorf("private CT diagnostics: %w", profileack.ErrRoleCapabilityRequired),
	} {
		n.Rejection = unknown
		reject(t, nil, e, profileack.ErrScopeDenied)
	}
	n.Offer.ProtocolVersions = []string{"2"}
	n.Rejection = nil
	reject(t, nil, e, profileack.ErrScopeDenied)
	n.Rejection = profileack.ErrUnsupportedProtocol
	reject(t, nil, e, profileack.ErrUnsupportedProtocol)
	n.Assignment.NodeID = otherID
	reject(t, nil, e, profileack.ErrScopeDenied)
	e.Authenticated = false
	reject(t, nil, e, profileack.ErrUnauthenticated)
}

func TestCTRejectionRespectsMajorBeforeRole(t *testing.T) {
	for _, tc := range []struct {
		name       string
		versions   []string
		code, want error
	}{
		{"v2-only role rejection contradicts offer", []string{"2"}, profileack.ErrRoleCapabilityRequired, profileack.ErrScopeDenied},
		{"v1 unsupported rejection contradicts offer", []string{"1"}, profileack.ErrUnsupportedProtocol, profileack.ErrScopeDenied},
		{"multiversion unsupported rejection contradicts offer", []string{"2", "1"}, profileack.ErrUnsupportedProtocol, profileack.ErrScopeDenied},
		{"v2-only unsupported rejection", []string{"2"}, profileack.ErrUnsupportedProtocol, profileack.ErrUnsupportedProtocol},
		{"v1 role rejection", []string{"1"}, profileack.ErrRoleCapabilityRequired, profileack.ErrRoleCapabilityRequired},
		{"multiversion role rejection", []string{"2", "1"}, profileack.ErrRoleCapabilityRequired, profileack.ErrRoleCapabilityRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := evidence(t)
			e.Negotiation.Offer.ProtocolVersions = tc.versions
			e.Negotiation.Offer.Protocols = []string{"AWG"} // Lacks the configured VLESS/WG protocols.
			e.Negotiation.Selection, e.Negotiation.Decision = profileack.Selection{}, profileack.Selection{}
			e.Negotiation.Rejection = tc.code
			for _, body := range []struct {
				name string
				wire []byte
			}{{"malformed", []byte(`{"scopeId":`)}, {"CE", ackFor(t, false)}, {"CF", ackFor(t, true)}} {
				t.Run(body.name, func(t *testing.T) { reject(t, body.wire, e, tc.want) })
			}
		})
	}
}

func TestCurrentDenyAckHasNoFeedReceipt(t *testing.T) {
	for _, ctCase := range []string{baseCase, selectedCase} {
		t.Run(ctCase, func(t *testing.T) {
			e, _ := evidence(t)
			e.Negotiation = negotiation(t, ctCase, e.Assignment)
			e.Current.Kind, e.Current.Access, e.Current.ConfigRef = "TOMBSTONE", "DENY", ""
			e.Entitlement.Enabled, e.Entitlement.DisableReasons = false, []string{"REVOKED"}
			changeIssued(&e, func(i *profileack.IssuedOperation) { i.Access, i.ConfigRef = "DENY", "" })
			issued := e.Issued[e.Current.Fence.OperationID]
			e.LocalOutcome = &profileack.VerifiedOutcome{Scope: issued.Scope, Fence: issued.Fence, Access: "DENY",
				RuntimeDigest: "fixture-local-denial", VerifiedAt: issued.IssuedAt.Add(time.Second)}
			w := replace(t, ackFor(t, false), `"effectiveAccess":"ALLOW"`, `"effectiveAccess":"DENY"`)
			w = replace(t, w, "fixture-local-runtime-digest", "fixture-local-denial")
			got, err := profileack.Accept(w, e)
			if err != nil || got != nil {
				t.Fatalf("current DENY is valid CE evidence only: %v", err)
			}
			reject(t, replace(t, w, "fixture-local-denial", "other-denial"), e, profileack.ErrConflict)
			reject(t, replace(t, w, "2026-12-24T11:00:00Z", "2026-12-24T11:00:00.000000001Z"), e, profileack.ErrConflict)
			e.LocalOutcome = nil
			reject(t, w, e, profileack.ErrConflict)
		})
	}
	e, _ := evidence(t)
	w := replace(t, ackFor(t, false), `"effectiveAccess":"ALLOW"`, `"effectiveAccess":"DENY"`)
	reject(t, w, e, profileack.ErrConflict)
}
