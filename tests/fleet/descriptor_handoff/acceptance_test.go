//go:build fleet_descriptor_handoff

package descriptorhandoff_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/profileack"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/managed/profile"
)

func TestMovingClockPreservesRuntimeVerificationTime(t *testing.T) {
	for _, access := range []profile.Access{profile.Allow, profile.Deny} {
		t.Run(string(access), func(t *testing.T) {
			j := newJoint(t)
			p, source := j.current("A"), j.agents["A"]
			in, binding := source.intent, source.binding
			if access == profile.Deny {
				p.Kind, p.Access, p.ConfigRef = "TOMBSTONE", string(access), ""
				p.Fence.OperationID = "cf000000-0000-4000-8000-000000000081"
				p.Fence.DesiredRevision, p.Fence.ProfileGeneration, p.Fence.RevocationRevision = "22", "2", "12"
				j.issue(p, in.ValidUntil)
				in.Key, in.Access, in.Tombstone = profileKey(p.Scope, p.Fence, source.selection), access, true
				binding = profile.ConfigBinding{}
			}
			// Use a separate run: the canonical EDGE probe in newJoint attests
			// a fixed outcome and cannot be rebound to our new observation.
			clock := in.IssuedAt.Add(time.Second)
			now := func() time.Time {
				clock = clock.Add(time.Nanosecond)
				return clock
			}
			r := &localRuntime{digest: "fixture-moving-clock", issued: j.issued}
			a, err := profile.NewAdapter(in.Key.Real, in.Key.Scope, source.selection.Selected, r, now)
			if err != nil {
				t.Fatal(err)
			}
			var first profile.ProfileAck
			var proof *profileack.VerifiedOutcome
			var observed profileack.VerifiedOutcome
			for i := range 2 {
				if err := a.Stage(in, binding); err != nil {
					t.Fatal(err)
				}
				if err := a.Apply(in.Key); err != nil {
					t.Fatal(err)
				}
				ack, err := a.Verify(in.Key)
				if err != nil || ack.EffectiveAccess != access || r.active != (access == profile.Allow) || r.outcome == nil {
					t.Fatalf("Verify did not confirm %s: %v", access, err)
				}
				if !clock.After(r.outcome.VerifiedAt) {
					t.Fatal("adapter did not read the clock after runtime confirmation")
				}
				if i == 0 {
					first, proof, observed = ack, r.outcome, *r.outcome
				} else if ack != first || r.outcome != proof || *r.outcome != observed {
					t.Fatal("retry changed the ACK or the independent runtime proof")
				}
				e := j.descriptorEvidence(p, proof)
				if access == profile.Deny {
					if got, err := profileack.Accept(encode(t, ack), e); err != nil || got != nil {
						t.Fatalf("Accept must accept the CE DENY ACK without a receipt: %v", err)
					}
				}
				out, err := a.Export(in.Key)
				if access == profile.Deny {
					if out != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrUnavailable) {
						t.Fatalf("DENY exported a descriptor: %v", err)
					}
					continue
				}
				if err != nil || out.ProfileAck != first {
					t.Fatalf("Export changed the verified ALLOW ACK: %v", err)
				}
				if got, err := profileack.Accept(encode(t, out), e); err != nil || got == nil || !got.VerifiedAt.Equal(observed.VerifiedAt) {
					t.Fatalf("Accept must issue a CF receipt with the runtime verification time: %v", err)
				}
			}
		})
	}
}

func TestACKMustMatchExactLocalOutcome(t *testing.T) {
	j := newJoint(t)
	p, a := j.current("A"), j.agents["A"]
	e := j.descriptorEvidence(p, a.runtime.outcome)
	for _, variant := range outcomeMutations(t, a.exported, e.Now) {
		t.Run(variant.name, func(t *testing.T) {
			j.rejectA(t, variant.wire, e, profileack.ErrConflict)
		})
	}
}

func TestStoredCTSelectionMustMatchDecisionOrder(t *testing.T) {
	for _, field := range []string{"protocols", "capabilities"} {
		t.Run(field, func(t *testing.T) {
			j := newJoint(t)
			p, a := j.current("A"), j.agents["A"]
			e := j.descriptorEvidence(p, a.runtime.outcome)
			stored := &e.Negotiation.Selection.Protocols
			if field == "capabilities" {
				stored = &e.Negotiation.Selection.Capabilities
			}
			// Mutate only stored order, with exactly the same members. Neither
			// the offer nor the independent upstream decision changes.
			*stored = slices.Clone(*stored)
			(*stored)[0], (*stored)[1] = (*stored)[1], (*stored)[0]
			j.rejectA(t, a.exported, e, profileack.ErrScopeDenied)
		})
	}
}

func TestUpstreamCTRejectionPrecedesACKDecoding(t *testing.T) {
	j := newJoint(t)
	p, a := j.current("A"), j.agents["A"]
	e := j.descriptorEvidence(p, a.runtime.outcome)
	// This offer covers A's VLESS, but omits WG from the configured protocols
	// in the successful fixture. Only upstream CT sees that full requirement.
	// A malformed body distinguishes the propagated error from ACK decoding.
	e.Negotiation.Offer.Protocols = []string{"VLESS", "AWG"}
	e.Negotiation.Selection = profileack.Selection{}
	e.Negotiation.Decision = profileack.Selection{}
	e.Negotiation.Rejection = profileack.ErrRoleCapabilityRequired
	j.rejectA(t, []byte(`{`), e, profileack.ErrRoleCapabilityRequired)
}

func (j *joint) rejectA(t *testing.T, wire []byte, e profileack.Evidence, want error) {
	t.Helper()
	rejectACK(t, wire, e, want)
	// Keep the publisher receipt and both probes; a rejected submission
	// contributes no A receipt and must not mask healthy B.
	p := j.current("A")
	p.AcceptedAck = nil
	j.setCurrent(p)
	j.project(t, "B")
}

type wireMutation struct {
	name string
	wire []byte
}

func outcomeMutations(t *testing.T, wire []byte, ownerNow time.Time) []wireMutation {
	t.Helper()
	fields := object(t, wire)
	var verifiedAt time.Time
	decode(t, fields["verifiedAt"], &verifiedAt)
	shifted := verifiedAt.Add(time.Nanosecond)
	if !shifted.Before(ownerNow) {
		t.Fatal("timestamp mutation must still precede the owner clock")
	}
	replace := func(field string, value any) []byte {
		prefix := `"` + field + `":`
		old := append([]byte(prefix), fields[field]...)
		if bytes.Count(wire, old) != 1 {
			t.Fatalf("expected one mutation target for %s", field)
		}
		return bytes.Replace(wire, old, append([]byte(prefix), encode(t, value)...), 1)
	}
	return []wireMutation{
		{"digest_only", replace("runtimeDigest", "fixture-different-local-outcome")},
		{"verified_at_plus_1ns", replace("verifiedAt", shifted)},
	}
}

func TestWithdrawnBindingCannotBeRestoredByReplay(t *testing.T) {
	j := newJoint(t)
	p, a := j.current("A"), j.agents["A"]
	if err := a.adapter.Stage(a.intent, profile.ConfigBinding{}); err != nil {
		t.Fatalf("E05 withdrawal: %v", err)
	}
	if err := a.adapter.Stage(a.intent, a.binding); !errors.Is(err, profile.ErrConflict) {
		t.Fatalf("E05 accepted a retry restoring the withdrawn binding: %v", err)
	}
	if got, err := a.adapter.Export(a.intent.Key); got != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrUnavailable) {
		t.Fatalf("E05 still exported the withdrawn binding: %v", err)
	}
	ack, err := a.adapter.Verify(a.intent.Key)
	if err != nil || !a.runtime.active || !bytes.Equal(encode(t, ack), a.ack) {
		t.Fatalf("withdrawing only the binding changed the verified local ALLOW: %v", err)
	}

	// Clear only the active reference. Keep the prior receipt, binding record,
	// EDGE observation and publication so no missing proof can mask the revoke.
	ref := p.ConfigRef
	p.ConfigRef = ""
	j.setCurrent(p)
	rejectACK(t, a.exported, j.descriptorEvidence(p, a.runtime.outcome), profileack.ErrStaleRevision)
	j.project(t, "B")
	delete(j.authority.Bindings, ref)
	rejectACK(t, a.exported, j.descriptorEvidence(p, a.runtime.outcome), profileack.ErrScopeDenied)
	j.project(t, "B")
}

func TestInvalidACKReplay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*joint, *profileack.Evidence)
		want   error
	}{
		{"clock_before_verification", func(_ *joint, e *profileack.Evidence) {
			e.Now = e.Issued[e.Current.Fence.OperationID].IssuedAt
		}, profileack.ErrStaleRevision},
		{"old_selected_CF_after_owner_opts_out", func(j *joint, e *profileack.Evidence) {
			e.Negotiation.Decision = j.ct[baseCase].decision // Keep the old selection and the same genuine offer.
		}, profileack.ErrScopeDenied},
		{"CT_selection_bound_to_old_assignment_generation", func(_ *joint, e *profileack.Evidence) {
			e.Negotiation.Assignment.AssignmentGeneration = "11"
		}, profileack.ErrScopeDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJoint(t)
			p, a := j.current("A"), j.agents["A"]
			e := j.descriptorEvidence(p, a.runtime.outcome)
			tc.change(j, &e)
			rejectACK(t, a.exported, e, tc.want)
		})
	}
}

func TestAOnlyACKDeadline(t *testing.T) {
	deadline := time.Date(2026, time.December, 24, 11, 15, 0, 0, time.UTC)
	j := newJointWith(t, jointOptions{aACKValidUntil: deadline})
	p, a := j.current("A"), j.agents["A"]
	bDeadline := j.issued[j.current("B").Fence.OperationID].ValidUntil
	if !j.issued[p.Fence.OperationID].ValidUntil.Equal(deadline) || !a.intent.ValidUntil.Equal(deadline) ||
		!bDeadline.Equal(j.fixtures.Ack.AckValidUntil) || !deadline.Before(bDeadline) {
		t.Fatal("require an A-only deadline set at issuance and propagated to E05; keep B's deadline unchanged")
	}

	j.authority.Context.Now = deadline.Add(-time.Nanosecond)
	got, err := profileack.Accept(a.exported, j.descriptorEvidence(p, a.runtime.outcome))
	if got == nil || err != nil {
		t.Fatalf("A must still receive a receipt one nanosecond before the deadline: %v", err)
	}
	p.AcceptedAck = got
	j.setCurrent(p)
	j.project(t, "A", "B")

	j.authority.Context.Now = deadline
	got, err = profileack.Accept(a.exported, j.descriptorEvidence(p, a.runtime.outcome))
	if got != nil || !errors.Is(err, profileack.ErrStaleRevision) {
		t.Fatalf("A at the exclusive deadline: want STALE_REVISION and no receipt; got %v, has receipt=%t", err, got != nil)
	}
	// This replay is the only A receipt input to E08. Keep B's receipt and
	// the published snapshot, bindings, and probes unchanged at the same clock.
	p.AcceptedAck = got
	j.setCurrent(p)
	j.project(t, "B")
}

func TestGlobalOfflineCutoff(t *testing.T) {
	j := newJoint(t)
	cutoff := time.Date(2026, time.December, 24, 11, 30, 0, 0, time.UTC)
	j.authority.Context.Now = cutoff.Add(-time.Nanosecond)
	j.project(t, "A", "B")
	j.authority.Context.Now = cutoff
	j.noProjection(t, "", feed.ErrUntrustedSnapshot)
}

func TestYearOneExpiryIsNotNull(t *testing.T) {
	j := newJoint(t)
	p, a := j.current("A"), j.agents["A"]
	if a.intent.ExpiresAt != nil || j.authority.Entitlement.ExpiresAt != nil ||
		j.authority.Receipt.Header.ExpiresAt != nil || j.snapshot.Header.ExpiresAt != nil {
		t.Fatal("require the canonical null expiry for the positive control")
	}
	j.project(t, "A", "B")

	// Decode the same explicit instant independently into the two owner inputs.
	yearOne := []byte(`{"expiresAt":"0001-01-01T00:00:00Z"}`)
	intent := a.intent
	decode(t, yearOne, &intent)
	decode(t, yearOne, &j.authority.Entitlement)
	if intent.ExpiresAt == nil || !intent.ExpiresAt.IsZero() ||
		j.authority.Entitlement.ExpiresAt == nil || !j.authority.Entitlement.ExpiresAt.IsZero() {
		t.Fatal("explicit year-one expiry must be present in both inputs")
	}
	runtime := &localRuntime{digest: "fixture-expired-local-outcome", issued: j.issued}
	adapter, err := profile.NewAdapter(intent.Key.Real, intent.Key.Scope, a.selection.Selected, runtime, func() time.Time { return intent.IssuedAt.Add(time.Second) })
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Stage(intent, a.binding); !errors.Is(err, profile.ErrPolicy) || runtime.staged != (profile.Attempt{}) || runtime.active {
		t.Fatalf("E05 staged an expired ALLOW: %v", err)
	}
	if got, err := adapter.Export(intent.Key); got != (profile.DescriptorProfileAck{}) || !errors.Is(err, profile.ErrPolicy) {
		t.Fatalf("E05 exported an expired ALLOW: %v", err)
	}
	rejectACK(t, a.exported, j.descriptorEvidence(p, a.runtime.outcome), profileack.ErrConflict)
	// A and B share this entitlement: the expired owner root denies both.
	j.noProjection(t, "", feed.ErrScopeDenied)
}

func TestUnverifiedACKInputs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*profileack.Evidence)
		want   error
	}{
		{"principal_not_authenticated", func(e *profileack.Evidence) { e.Authenticated = false }, profileack.ErrUnauthenticated},
		{"local_outcome_not_verified", func(e *profileack.Evidence) { e.LocalOutcome = nil }, profileack.ErrConflict},
		{"owner_CT_decision_missing", func(e *profileack.Evidence) { e.Negotiation.Decision = profileack.Selection{} }, profileack.ErrScopeDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJoint(t)
			p, a := j.current("A"), j.agents["A"]
			e := j.descriptorEvidence(p, a.runtime.outcome)
			tc.change(&e)
			j.rejectA(t, a.exported, e, tc.want)
		})
	}
	t.Run("wire_cannot_supply_local_proof", func(t *testing.T) {
		j := newJoint(t)
		p, a := j.current("A"), j.agents["A"]
		body := object(t, a.exported)
		body["localOutcomeVerified"] = json.RawMessage(`true`)
		j.rejectA(t, encode(t, body), j.descriptorEvidence(p, nil), profileack.ErrInvalidSyntax)
	})
}
