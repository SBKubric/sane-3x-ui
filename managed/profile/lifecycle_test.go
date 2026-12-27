package profile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestVerifiedAckAndDescriptorMatchGoldens(t *testing.T) {
	a, runtime, intent, binding := fixture(t, true)
	key := intent.Key
	if err := a.Stage(intent, binding); err != nil {
		t.Fatal(err)
	}
	if runtime.active || runtime.staged.Key != key {
		t.Fatal("stage must prepare the exact target without activating")
	}
	if _, err := a.Verify(key); !errors.Is(err, ErrNotReady) {
		t.Fatalf("stage is not an applied ACK: %v", err)
	}
	if err := a.Apply(key); err != nil {
		t.Fatal(err)
	}
	if runtime.active {
		t.Fatal("runtime activated before verification")
	}
	if _, err := a.Export(key); !errors.Is(err, ErrNotReady) {
		t.Fatalf("apply alone must not export: %v", err)
	}
	ack, err := a.Verify(key)
	if err != nil || !runtime.active {
		t.Fatalf("verification must confirm effective ALLOW: %v", err)
	}
	matchJSON(t, ack, golden(t, "ce/entitlement.golden.json", "real-profile-ack"))
	extended, err := a.Export(key)
	if err != nil {
		t.Fatal(err)
	}
	matchJSON(t, extended, golden(t, "cf/wire.golden.json", "extended-allow-ack"))
	matchJSON(t, extended.ProfileDescriptor, golden(t, "cf/wire.golden.json", "protected-descriptor"))
}

func TestInvalidRuntimeConfirmationFailsClosed(t *testing.T) {
	for _, access := range []Access{Allow, Deny} {
		t.Run(string(access), func(t *testing.T) {
			for _, tc := range []struct {
				name string
				edit func(*Outcome, Intent, *time.Time)
				want error
			}{
				{"zero", func(o *Outcome, _ Intent, _ *time.Time) { o.VerifiedAt = time.Time{} }, ErrVerification},
				{"before_issue", func(o *Outcome, in Intent, _ *time.Time) { o.VerifiedAt = in.IssuedAt.Add(-time.Nanosecond) }, ErrVerification},
				{"future", func(o *Outcome, _ Intent, now *time.Time) { o.VerifiedAt = now.Add(time.Nanosecond) }, ErrVerification},
				{"deadline_during_action", func(_ *Outcome, in Intent, now *time.Time) { *now = in.ValidUntil }, ErrPolicy},
				{"different_attempt_same_key", func(o *Outcome, _ Intent, _ *time.Time) { o.Attempt.token = new(byte) }, ErrVerification},
				{"different_access", func(o *Outcome, _ Intent, _ *time.Time) {
					if o.Access == Allow {
						o.Access = Deny
					} else {
						o.Access = Allow
					}
				}, ErrVerification},
			} {
				t.Run(tc.name, func(t *testing.T) {
					a, r, in, ref := fixture(t, true)
					now := in.IssuedAt.Add(time.Second)
					a.now = func() time.Time { return now }
					edit := func(o *Outcome) { tc.edit(o, in, &now) }
					if access == Allow {
						r.alterActivation = edit
					} else {
						in.Access, ref = Deny, ConfigBinding{}
						r.alterEvidence = edit
					}
					mustStage(t, a, in, ref)
					mustApply(t, a, in.Key)
					if got, err := a.Verify(in.Key); got != (ProfileAck{}) || !errors.Is(err, tc.want) || r.active || r.applied != (Attempt{}) {
						t.Fatalf("Verify did not reject and clear the invalid confirmation: %v", err)
					}
					wantExport := ErrNotReady
					if tc.want == ErrPolicy {
						wantExport = ErrPolicy
					}
					if got, err := a.Export(in.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, wantExport) {
						t.Fatalf("Export exposed the invalid confirmation: %v", err)
					}
				})
			}
		})
	}
}

func TestRetireFencesAssignmentEvenAfterExactRetry(t *testing.T) {
	a, runtime, intent, binding := fixture(t, true)
	verifyIntent(t, a, intent, binding)
	a.Retire()
	if runtime.active {
		t.Fatal("retired slot is still active")
	}
	if err := a.Stage(intent, binding); !errors.Is(err, ErrStale) {
		t.Fatalf("retired assignment staged again: %v", err)
	}
	if err := a.Apply(intent.Key); !errors.Is(err, ErrStale) {
		t.Fatalf("retired assignment applied again: %v", err)
	}
	if got, err := a.Export(intent.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrStale) {
		t.Fatalf("retired assignment exported again: %v", err)
	}
}

func verifyIntent(t *testing.T, a *Adapter, in Intent, binding ConfigBinding) ProfileAck {
	t.Helper()
	if err := a.Stage(in, binding); err != nil {
		t.Fatal(err)
	}
	if err := a.Apply(in.Key); err != nil {
		t.Fatal(err)
	}
	ack, err := a.Verify(in.Key)
	if err != nil {
		t.Fatal(err)
	}
	return ack
}

// Only the runtime is faked. Every assertion crosses the adapter's own interface.
type fakeRuntime struct {
	staged, applied Attempt
	appliedExpiry   *time.Time
	access          Access
	active          bool
	digest          string
	stageErr        error
	applyErr        error
	verifyErr       error
	activateErr     error
	alterEvidence   func(*Outcome)
	alterActivation func(*Outcome)
	applyCalls      int
	verifyCalls     int
	activateCalls   int
}

func (r *fakeRuntime) Disable(real RealScope, scope ProfileScope) {
	if r.staged != (Attempt{}) && (r.staged.Key.Real != real || r.staged.Key.Scope != scope) {
		panic("cross-slot disable")
	}
	r.staged, r.applied, r.access, r.active = Attempt{}, Attempt{}, "", false
	r.appliedExpiry = nil
}

func (r *fakeRuntime) StageDisabled(attempt Attempt) error {
	r.staged = attempt
	return r.stageErr
}

func (r *fakeRuntime) Apply(attempt Attempt, in Intent) error {
	r.applyCalls++
	if r.staged != attempt || in.Key != attempt.Key {
		return errors.New("not staged")
	}
	r.applied, r.access = attempt, in.Access
	r.appliedExpiry = in.ExpiresAt
	return r.applyErr
}

func (r *fakeRuntime) Verify(attempt Attempt, now func() time.Time) (Outcome, error) {
	r.verifyCalls++
	if r.applied != attempt || r.verifyErr != nil {
		return Outcome{}, r.verifyErr
	}
	o := r.outcome()
	if r.access == Deny {
		o.VerifiedAt = now()
	}
	if r.alterEvidence != nil {
		r.alterEvidence(&o)
	}
	return o, nil
}

func (r *fakeRuntime) Activate(attempt Attempt, now func() time.Time) (Outcome, error) {
	r.activateCalls++
	if r.applied != attempt || r.access != Allow {
		return Outcome{}, errors.New("wrong activation attempt")
	}
	r.active = true
	if r.activateErr != nil {
		return Outcome{}, r.activateErr
	}
	o := r.outcome()
	o.VerifiedAt = now()
	if r.alterActivation != nil {
		r.alterActivation(&o)
	}
	return o, nil
}

func (r *fakeRuntime) outcome() Outcome {
	return Outcome{Attempt: r.applied, Access: r.access, EnforcementVerified: true, RuntimeDigest: r.digest}
}

func fixture(t *testing.T, negotiated bool) (*Adapter, *fakeRuntime, Intent, ConfigBinding) {
	t.Helper()
	var desired struct {
		NodeID, ChainID, AgentIncarnation, DesiredRevision string
		Assignment                                         struct{ AssignmentID, Role, Generation, DocumentRevision string }
		Profiles                                           []struct {
			Scope                                            ProfileScope
			OperationID, DesiredGeneration, TopologyRevision string
			DesiredAccess                                    Access
			Entitlement                                      struct {
				SubscriptionID, EntitlementRevision string
				Enabled                             bool
				DisableReasons                      []string
				QuotaBytes                          *string
				ExpiresAt                           *time.Time
				PendingDurationMs                   string
			}
		}
	}
	decode(t, golden(t, "ce/entitlement.golden.json", "real-desired-with-business-items"), &desired)
	var expected ProfileAck
	decode(t, golden(t, "ce/entitlement.golden.json", "real-profile-ack"), &expected)
	var descriptor ProtectedDescriptor
	decode(t, golden(t, "cf/wire.golden.json", "protected-descriptor"), &descriptor)
	var scenarios struct {
		Ack struct {
			IssuedRevocationRevision string
			IssuedAt, AckValidUntil  time.Time
		}
		ConfigBindings map[string]struct {
			Scope ProfileScope
			Fence struct {
				NodeID, AssignmentID, AssignmentGeneration, AgentIncarnation     string
				OperationID, DesiredRevision, DocumentRevision, TopologyRevision string
				ProfileGeneration, EntitlementRevision, RevocationRevision       string
			}
		}
	}
	decode(t, contractFile(t, "cf/scenarios.golden.json"), &scenarios)
	p := desired.Profiles[0]
	real := RealScope{NodeID: desired.NodeID, ChainID: desired.ChainID, AssignmentID: desired.Assignment.AssignmentID,
		Generation: desired.Assignment.Generation, AgentIncarnation: desired.AgentIncarnation, Role: desired.Assignment.Role, Status: "ASSIGNED"}
	key := Key{Real: real, Scope: p.Scope, OperationID: p.OperationID, DesiredRevision: desired.DesiredRevision,
		DocumentRevision: desired.Assignment.DocumentRevision, TopologyRevision: p.TopologyRevision, ProfileGeneration: p.DesiredGeneration,
		EntitlementRevision: p.Entitlement.EntitlementRevision, RevocationRevision: scenarios.Ack.IssuedRevocationRevision}
	intent := Intent{Key: key, Access: p.DesiredAccess, EntitlementSubscriptionID: p.Entitlement.SubscriptionID,
		Enabled: p.Entitlement.Enabled, Restricted: len(p.Entitlement.DisableReasons) != 0, Deferred: p.Entitlement.PendingDurationMs != "",
		IssuedAt: scenarios.Ack.IssuedAt, ValidUntil: scenarios.Ack.AckValidUntil}
	if p.Entitlement.QuotaBytes != nil {
		intent.QuotaBytes = *p.Entitlement.QuotaBytes
	}
	intent.ExpiresAt = p.Entitlement.ExpiresAt
	record := scenarios.ConfigBindings[descriptor.ConfigRef]
	f := record.Fence
	binding := ConfigBinding{ConfigRef: descriptor.ConfigRef, Key: Key{
		Real: RealScope{NodeID: f.NodeID, ChainID: record.Scope.ChainID, AssignmentID: f.AssignmentID,
			Generation: f.AssignmentGeneration, AgentIncarnation: f.AgentIncarnation, Role: "REAL", Status: "ASSIGNED"},
		Scope: record.Scope, OperationID: f.OperationID, DesiredRevision: f.DesiredRevision, DocumentRevision: f.DocumentRevision,
		TopologyRevision: f.TopologyRevision, ProfileGeneration: f.ProfileGeneration, EntitlementRevision: f.EntitlementRevision,
		RevocationRevision: f.RevocationRevision}}
	runtime := &fakeRuntime{digest: expected.RuntimeDigest}
	a, err := NewAdapter(real, p.Scope, negotiated, runtime, func() time.Time { return expected.VerifiedAt })
	if err != nil {
		t.Fatal(err)
	}
	return a, runtime, intent, binding
}

func contractFile(t *testing.T, path string) []byte {
	t.Helper()
	const root = "../../fleet/contracts/v1"
	data, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		t.Fatalf("immutable contracts (%s): %v", path, err)
	}
	return data
}

func golden(t *testing.T, path, name string) []byte {
	t.Helper()
	var bundle struct{ Cases []struct{ Name, Wire string } }
	decode(t, contractFile(t, path), &bundle)
	for _, c := range bundle.Cases {
		if c.Name == name && c.Wire != "" {
			return []byte(c.Wire)
		}
	}
	t.Fatalf("golden %s/%s not found", path, name)
	return nil
}

func decode(t *testing.T, data []byte, target any) {
	t.Helper()
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}

func matchJSON(t *testing.T, actual any, expected []byte) {
	t.Helper()
	data, err := json.Marshal(actual)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	decode(t, data, &got)
	decode(t, expected, &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("wire shape mismatch:\n got %s\nwant %s", data, expected)
	}
}
