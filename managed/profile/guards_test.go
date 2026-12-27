package profile

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPerRealScopePrecedesStaleFence(t *testing.T) {
	const foreign = "cf000000-0000-4000-8000-000000000090"
	for _, tc := range []struct {
		name string
		edit func(*Key)
		want error
	}{
		{"chain", func(k *Key) { k.Real.ChainID, k.Scope.ChainID = foreign, foreign }, ErrScope},
		{"node", func(k *Key) { k.Real.NodeID = foreign }, ErrScope},
		{"assignment", func(k *Key) { k.Real.AssignmentID = foreign }, ErrScope},
		{"role", func(k *Key) { k.Real.Role = "BRIDGE" }, ErrScope},
		{"pending", func(k *Key) { k.Real.Status = "PENDING" }, ErrScope},
		{"profile", func(k *Key) { k.Scope.ProfileID = foreign }, ErrScope},
		{"subscription", func(k *Key) { k.Scope.SubscriptionID = foreign }, ErrScope},
		{"protocol", func(k *Key) { k.Scope.Protocol = "WG" }, ErrScope},
		{"default-vs-route", func(k *Key) { k.Scope.Role = "DEFAULT" }, ErrScope},
		{"incarnation", func(k *Key) { k.Real.AgentIncarnation = foreign }, ErrStale},
		{"assignment-generation", func(k *Key) { k.Real.Generation = "11" }, ErrStale},
		{"issued-operation", func(k *Key) { k.OperationID = foreign }, ErrStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, runtime, in, ref := fixture(t, true)
			ack := verifyIntent(t, a, in, ref)
			bad := in
			tc.edit(&bad.Key)
			if tc.want == ErrScope {
				bad.Key.DesiredRevision = "0"
			}
			stageWant := tc.want
			if tc.name == "issued-operation" {
				stageWant = ErrConflict // Same desired revision cannot change its issued operation.
			}
			if err := a.Stage(bad, ConfigBinding{}); !errors.Is(err, stageWant) {
				t.Fatalf("stage: got %v, want %v", err, stageWant)
			}
			if err := a.Apply(bad.Key); !errors.Is(err, tc.want) {
				t.Fatalf("apply: got %v, want %v", err, tc.want)
			}
			if got, err := a.Verify(bad.Key); got != (ProfileAck{}) || !errors.Is(err, tc.want) {
				t.Fatalf("verify: got ACK=%v, error=%v", got != (ProfileAck{}), err)
			}
			if got, err := a.Export(bad.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, tc.want) {
				t.Fatalf("export: got descriptor=%v, error=%v", got != (DescriptorProfileAck{}), err)
			}
			if got, err := a.Verify(in.Key); got != ack || err != nil || !runtime.active || runtime.applyCalls != 1 || runtime.verifyCalls != 1 {
				t.Fatalf("foreign or stale request changed current slot: %v", err)
			}
		})
	}
}

func TestRealFailureDoesNotInvalidateSiblingAtEqualRevisions(t *testing.T) {
	a, runtimeA, in, ref := fixture(t, true)
	runtimeB := &fakeRuntime{digest: runtimeA.digest}
	other := in
	other.Key.Real.NodeID = "cf000000-0000-4000-8000-000000000061"
	other.Key.Real.AssignmentID = "cf000000-0000-4000-8000-000000000062"
	other.Key.Real.ChainID = "cf000000-0000-4000-8000-000000000063"
	other.Key.Scope.ChainID = other.Key.Real.ChainID
	other.Key.Scope.ProfileID = "cf000000-0000-4000-8000-000000000064"
	other.Key.Scope.Protocol = "WG"
	other.Key.OperationID = "cf000000-0000-4000-8000-000000000065"
	otherRef := ConfigBinding{Key: other.Key, ConfigRef: "cf000000-0000-4000-8000-000000000066"}
	b, err := NewAdapter(other.Key.Real, other.Key.Scope, true, runtimeB, func() time.Time { return other.IssuedAt })
	if err != nil {
		t.Fatal(err)
	}
	verifyIntent(t, b, other, otherRef)
	mustStage(t, a, in, ref)
	mustApply(t, a, in.Key)
	runtimeA.alterEvidence = func(out *Outcome) { out.Attempt = runtimeB.applied }
	if got, err := a.Verify(in.Key); got != (ProfileAck{}) || !errors.Is(err, ErrVerification) || runtimeA.active {
		t.Fatalf("sibling's outcome verified the wrong chain: %v", err)
	}
	got, err := b.Export(other.Key)
	if err != nil || !runtimeB.active || got.ProfileDescriptor.Scope != other.Key.Scope || got.ProfileDescriptor.ConfigRef != otherRef.ConfigRef {
		t.Fatalf("failed sibling changed this chain: %v", err)
	}
}

func TestConfigBindingMustBeIndependentExactAndImmutableForReplay(t *testing.T) {
	a, runtime, in, ref := fixture(t, true)
	const foreign = "cf000000-0000-4000-8000-000000000091"
	badSubscription := in
	badSubscription.EntitlementSubscriptionID = foreign
	if err := a.Stage(badSubscription, ref); !errors.Is(err, ErrScope) || runtime.staged != (Attempt{}) {
		t.Fatalf("embedded foreign entitlement reached runtime: %v", err)
	}
	for _, tc := range []struct {
		name string
		edit func(*ConfigBinding)
		want error
	}{
		{"foreign-profile-even-with-old-document", func(b *ConfigBinding) { b.Key.Scope.ProfileID, b.Key.DocumentRevision = foreign, "17" }, ErrScope},
		{"old-binder-fence-for-the-same-ref", func(b *ConfigBinding) { b.Key.DocumentRevision = "17" }, ErrStale},
		{"not-a-ref", func(b *ConfigBinding) { b.ConfigRef = "https://example.invalid/config" }, ErrScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := ref
			tc.edit(&bad)
			if err := a.Stage(in, bad); !errors.Is(err, tc.want) || runtime.staged != (Attempt{}) {
				t.Fatalf("bad binding reached runtime: %v", err)
			}
		})
	}
	verifyIntent(t, a, in, ref)
	swapped := ref
	swapped.ConfigRef = foreign
	if err := a.Stage(in, swapped); !errors.Is(err, ErrConflict) {
		t.Fatalf("exact-revision retry swapped ref: %v", err)
	}
	got, err := a.Export(in.Key)
	if err != nil || got.ProfileDescriptor.ConfigRef != ref.ConfigRef {
		t.Fatalf("verified binding changed: %v", err)
	}
}

func TestOwnerWithdrawsBindingWithoutChangingVerifiedCEAccess(t *testing.T) {
	a, runtime, in, ref := fixture(t, true)
	want := verifyIntent(t, a, in, ref)
	for _, tc := range []struct {
		name string
		edit func(*Intent)
		want error
	}{
		{"foreign", func(i *Intent) { i.Key.Scope.ChainID = "cf000000-0000-4000-8000-000000000091" }, ErrScope},
		{"stale", func(i *Intent) { i.Key.DesiredRevision = "0" }, ErrStale},
		{"unrelated-operation", func(i *Intent) { i.Key.OperationID = "cf000000-0000-4000-8000-000000000091" }, ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := in
			tc.edit(&other)
			if err := a.Stage(other, ConfigBinding{}); !errors.Is(err, tc.want) {
				t.Fatalf("unrelated withdrawal: %v", err)
			}
			if got, err := a.Export(in.Key); err != nil || got.ProfileDescriptor.ConfigRef != ref.ConfigRef {
				t.Fatalf("unrelated withdrawal changed verified binding: %v", err)
			}
		})
	}
	mustStage(t, a, in, ConfigBinding{})
	mustStage(t, a, in, ConfigBinding{}) // Idempotent withdrawal.
	if got, err := a.Export(in.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("withdrawn descriptor still exportable: %v", err)
	}
	if err := a.Stage(in, ref); !errors.Is(err, ErrConflict) {
		t.Fatalf("binding replay resurrected withdrawn reference: %v", err)
	}
	if got, err := a.Export(in.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("descriptor returned after stale replay: %v", err)
	}
	if got, err := a.Verify(in.Key); err != nil || got != want || !runtime.active || runtime.applyCalls != 1 || runtime.verifyCalls != 1 || runtime.activateCalls != 1 {
		t.Fatalf("withdrawal changed verified CE access: %v", err)
	}
}

func TestCachedProofRejectsClockRollbackBeforeVerifiedAt(t *testing.T) {
	for _, step := range []string{"stage", "apply", "verify", "export"} {
		t.Run(step, func(t *testing.T) {
			a, r, in, ref := fixture(t, true)
			ack := verifyIntent(t, a, in, ref)
			if !ack.VerifiedAt.After(in.IssuedAt) {
				t.Fatal("fixture must allow a rollback within the ACK window")
			}
			now := ack.VerifiedAt
			a.now = func() time.Time { return now }
			if got, err := a.Export(in.Key); err != nil || got.VerifiedAt != now {
				t.Fatalf("verifiedAt == now should be usable: %v", err)
			}
			now = in.IssuedAt
			var err error
			switch step {
			case "stage":
				err = a.Stage(in, ref)
			case "apply":
				err = a.Apply(in.Key)
			case "verify":
				var got ProfileAck
				got, err = a.Verify(in.Key)
				if got != (ProfileAck{}) {
					t.Fatal("future cached ACK returned")
				}
			case "export":
				var got DescriptorProfileAck
				got, err = a.Export(in.Key)
				if got != (DescriptorProfileAck{}) {
					t.Fatal("descriptor returned with future ACK")
				}
			}
			if !errors.Is(err, ErrPolicy) || r.active {
				t.Fatalf("clock rollback did not fail closed: %v", err)
			}
			now = ack.VerifiedAt
			if err := a.Stage(in, ref); !errors.Is(err, ErrPolicy) || r.applyCalls != 1 || r.verifyCalls != 1 || r.activateCalls != 1 {
				t.Fatalf("clock recovery refreshed the same blocked ACK: %v", err)
			}
		})
	}
}

func TestVerifiedBaseAckCannotCreateDescriptorWithoutOptInOrBinding(t *testing.T) {
	for _, negotiated := range []bool{false, true} {
		t.Run(map[bool]string{false: "base-selection", true: "no-binding"}[negotiated], func(t *testing.T) {
			a, _, in, b := fixture(t, negotiated)
			if negotiated {
				b = ConfigBinding{}
			}
			ack := verifyIntent(t, a, in, b)
			matchJSON(t, ack, golden(t, "ce/entitlement.golden.json", "real-profile-ack"))
			if got, err := a.Export(in.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("unexpected handoff: %v", err)
			}
		})
	}
}

func TestRetryClearsPartialRuntimeAndRejectsLateEvidence(t *testing.T) {
	a, r, in, b := fixture(t, true)
	const diagnostic = "SYNTHETIC-CREDENTIAL-MUST-NOT-ESCAPE"
	opaqueErr := errors.New(diagnostic)
	r.stageErr = opaqueErr
	assertRedacted(t, a.Stage(in, b), ErrRuntime, diagnostic)
	if r.staged != (Attempt{}) || r.active {
		t.Fatal("partial stage left runtime state")
	}
	r.stageErr = nil
	mustStage(t, a, in, b)
	r.applyErr = opaqueErr
	assertRedacted(t, a.Apply(in.Key), ErrRuntime, diagnostic)
	if r.applied != (Attempt{}) || r.active {
		t.Fatal("partial apply left runtime state")
	}
	r.applyErr = nil
	mustStage(t, a, in, b)
	mustApply(t, a, in.Key)
	previous := r.applied
	r.verifyErr = opaqueErr
	if got, err := a.Verify(in.Key); got != (ProfileAck{}) {
		t.Fatal("failed verification returned ACK")
	} else {
		assertRedacted(t, err, ErrVerification, diagnostic)
	}
	r.verifyErr = nil
	mustStage(t, a, in, b)
	mustApply(t, a, in.Key)
	r.alterEvidence = func(out *Outcome) { out.Attempt = previous }
	if got, err := a.Verify(in.Key); got != (ProfileAck{}) || !errors.Is(err, ErrVerification) || r.active || r.activateCalls != 0 {
		t.Fatalf("same-key prior attempt reached activation: %v", err)
	}
	if got, err := a.Export(in.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrNotReady) {
		t.Fatalf("failed retry exported: %v", err)
	}
	r.alterEvidence = nil
	mustStage(t, a, in, b)
	mustApply(t, a, in.Key)
	r.activateErr = opaqueErr
	if got, err := a.Verify(in.Key); got != (ProfileAck{}) || r.active {
		t.Fatal("partial activation retained access or returned ACK")
	} else {
		assertRedacted(t, err, ErrRuntime, diagnostic)
	}
	r.activateErr = nil
	first := verifyIntent(t, a, in, b)
	applyCalls, verifyCalls := r.applyCalls, r.verifyCalls
	a.now = func() time.Time { return first.VerifiedAt.Add(time.Second) }
	if retry := verifyIntent(t, a, in, b); retry != first || r.applyCalls != applyCalls || r.verifyCalls != verifyCalls {
		t.Fatal("exact successful retry reapplied or refreshed verifiedAt")
	}
}

func TestConcurrentExactRetriesDoNotReapply(t *testing.T) {
	a, runtime, in, ref := fixture(t, true)
	want := verifyIntent(t, a, in, ref)
	var retries sync.WaitGroup
	for i := 0; i < 8; i++ {
		retries.Go(func() {
			if err := a.Stage(in, ref); err != nil {
				t.Error(err)
				return
			}
			if err := a.Apply(in.Key); err != nil {
				t.Error(err)
				return
			}
			if got, err := a.Verify(in.Key); err != nil || got != want {
				t.Errorf("retry changed ACK: %v", err)
			}
		})
	}
	retries.Wait()
	if runtime.applyCalls != 1 || runtime.verifyCalls != 1 {
		t.Fatal("concurrent retry reached the runtime again")
	}
}

func TestRuntimeOutcomeMustMatchCTEffectiveAck(t *testing.T) {
	var contract struct {
		Cases []struct {
			Name         string
			AckOverrides struct{ AppliedGeneration, DocumentRevision string }
		}
	}
	decode(t, contractFile(t, "ct/fixtures/ack.json"), &contract)
	var oldAppliedGeneration, oldDocument string
	for _, c := range contract.Cases {
		switch c.Name {
		case "desired-not-applied":
			oldAppliedGeneration = c.AckOverrides.AppliedGeneration
		case "stale-document-revision":
			oldDocument = c.AckOverrides.DocumentRevision
		}
	}
	if oldAppliedGeneration == "" || oldDocument == "" {
		t.Fatal("CT effective ACK controls disappeared")
	}
	for _, tc := range []struct {
		name string
		edit func(*Outcome)
	}{
		{"desired-not-applied", func(o *Outcome) { o.Attempt.Key.Real.Generation = oldAppliedGeneration }},
		{"stale-document-revision", func(o *Outcome) { o.Attempt.Key.DocumentRevision = oldDocument }},
		{"not-the-intended-access", func(o *Outcome) { o.Access = Deny }},
		{"no-limiter-or-runtime-proof", func(o *Outcome) { o.EnforcementVerified = false }},
		{"no-runtime-handle", func(o *Outcome) { o.RuntimeDigest = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, runtime, in, ref := fixture(t, true)
			if tc.name == "stale-document-revision" {
				in.Key.DocumentRevision, ref.Key.DocumentRevision = "9007199254740993", "9007199254740993"
			}
			mustStage(t, a, in, ref)
			mustApply(t, a, in.Key)
			runtime.alterEvidence = tc.edit
			if got, err := a.Verify(in.Key); got != (ProfileAck{}) || !errors.Is(err, ErrVerification) || runtime.active || runtime.activateCalls != 0 {
				t.Fatalf("bad runtime evidence accepted: %v", err)
			}
		})
	}
}

func TestNewFenceRejectsEarlierRetryEvenWhenStagingFails(t *testing.T) {
	a, r, in, b := fixture(t, true)
	verifyIntent(t, a, in, b)
	newer := in
	newer.Key.DesiredRevision = "22" // CE-only change, same CT document and assignment.
	newer.Key.EntitlementRevision = "9"
	newerBinding := b
	newerBinding.Key = newer.Key
	r.stageErr = errors.New("synthetic runtime failure")
	if err := a.Stage(newer, newerBinding); !errors.Is(err, ErrRuntime) || r.active {
		t.Fatalf("new fence did not retire previous state: %v", err)
	}
	if err := a.Stage(in, b); !errors.Is(err, ErrStale) {
		t.Fatalf("old stage retry: %v", err)
	}
	if err := a.Apply(in.Key); !errors.Is(err, ErrStale) {
		t.Fatalf("old apply retry: %v", err)
	}
	if got, err := a.Export(in.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrStale) {
		t.Fatalf("old ref remained exportable: %v", err)
	}
	r.stageErr = nil
	regressed := newer
	regressed.Key.DesiredRevision, regressed.Key.EntitlementRevision = "23", "8"
	if err := a.Stage(regressed, ConfigBinding{}); !errors.Is(err, ErrStale) {
		t.Fatalf("new desired disguised old entitlement as current: %v", err)
	}
	verifyIntent(t, a, newer, newerBinding)
	if _, err := a.Export(newer.Key); err != nil || !r.active {
		t.Fatalf("current retry failed: %v", err)
	}
}

func TestTombstoneMatchesCEAndPermanentlyFencesDefault(t *testing.T) {
	_, r, basis, _ := fixture(t, true)
	var current struct{ Scope ProfileScope }
	decode(t, golden(t, "ce/entitlement.golden.json", "published-default"), &current)
	var tomb struct {
		ProfileID, SubscriptionID, OperationID, DesiredGeneration, TopologyRevision string
	}
	decode(t, golden(t, "ce/entitlement.golden.json", "real-revoke-tombstone"), &tomb)
	if current.Scope.ProfileID != tomb.ProfileID || current.Scope.SubscriptionID != tomb.SubscriptionID {
		t.Fatal("CE golden tombstone does not target the DEFAULT profile")
	}
	a, err := NewAdapter(basis.Key.Real, current.Scope, true, r, func() time.Time { return basis.IssuedAt.Add(time.Second) })
	if err != nil {
		t.Fatal(err)
	}
	in := basis
	in.Key.Scope = current.Scope
	in.Key.DesiredRevision, in.Key.ProfileGeneration, in.Key.TopologyRevision = "20", "6", tomb.TopologyRevision
	binding := ConfigBinding{Key: in.Key, ConfigRef: "cf000000-0000-4000-8000-000000000021"}
	verifyIntent(t, a, in, binding)
	deny := in
	deny.Key.DesiredRevision, deny.Key.ProfileGeneration, deny.Key.OperationID = "21", tomb.DesiredGeneration, tomb.OperationID
	deny.Key.RevocationRevision = "12"
	deny.Access, deny.Tombstone = Deny, true
	deny.EntitlementSubscriptionID = tomb.SubscriptionID
	expired := time.Time{}
	deny.Enabled, deny.Restricted, deny.QuotaBytes, deny.ExpiresAt = false, true, "0", &expired
	r.stageErr = errors.New("synthetic deny staging failure")
	if err := a.Stage(deny, ConfigBinding{}); !errors.Is(err, ErrRuntime) || r.active {
		t.Fatalf("tombstone did not fence while local deny was unverified: %v", err)
	}
	if got, err := a.Verify(deny.Key); got != (ProfileAck{}) || !errors.Is(err, ErrNotReady) {
		t.Fatalf("failed tombstone issued false DENY ACK: %v", err)
	}
	if got, err := a.Export(in.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrStale) {
		t.Fatalf("old DEFAULT descriptor survived tombstone: %v", err)
	}
	r.stageErr = nil
	ack := verifyIntent(t, a, deny, ConfigBinding{})
	matchJSON(t, ack, golden(t, "ce/entitlement.golden.json", "real-tombstone-ack"))
	if got, err := a.Export(deny.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrUnavailable) || r.active {
		t.Fatalf("DENY could export or still serves access: %v", err)
	}
	resurrect := in
	resurrect.Key = deny.Key
	resurrect.Key.DesiredRevision, resurrect.Key.ProfileGeneration = "22", "8"
	if err := a.Stage(resurrect, ConfigBinding{}); !errors.Is(err, ErrStale) {
		t.Fatalf("fresh fencing numbers resurrected tombstone: %v", err)
	}
}

func TestCurrentPolicyAndTrustedTimeGateEachTransition(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Intent)
	}{
		{"manual-disable", func(in *Intent) { in.Enabled = false }},
		{"positive-but-exhausted", func(in *Intent) { in.Restricted, in.QuotaBytes = true, "7" }},
		{"finite-zero", func(in *Intent) { in.QuotaBytes = "0" }},
		{"deferred", func(in *Intent) { in.Deferred = true }},
		{"expires-exactly-now", func(in *Intent) {
			deadline := in.IssuedAt.Add(time.Second)
			in.ExpiresAt = &deadline
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, in, ref := fixture(t, true)
			tc.edit(&in)
			if err := a.Stage(in, ref); !errors.Is(err, ErrPolicy) || r.staged != (Attempt{}) || r.active {
				t.Fatalf("ineligible ALLOW not blocked: %v", err)
			}
		})
	}
	for _, step := range []string{"apply", "during-verify", "export"} {
		t.Run(step, func(t *testing.T) {
			a, r, in, ref := fixture(t, true)
			now := in.IssuedAt
			a.now = func() time.Time { return now }
			mustStage(t, a, in, ref)
			switch step {
			case "apply":
				now = time.Time{} // No trusted clock.
				if err := a.Apply(in.Key); !errors.Is(err, ErrPolicy) {
					t.Fatalf("apply without trusted time: %v", err)
				}
			case "during-verify":
				mustApply(t, a, in.Key)
				r.alterEvidence = func(*Outcome) { now = in.ValidUntil }
				if got, err := a.Verify(in.Key); got != (ProfileAck{}) || !errors.Is(err, ErrPolicy) {
					t.Fatalf("expiry during verification issued ACK: %v", err)
				}
			case "export":
				verifyIntent(t, a, in, ref)
				now = in.ValidUntil
				if got, err := a.Export(in.Key); got != (DescriptorProfileAck{}) || !errors.Is(err, ErrPolicy) {
					t.Fatalf("expired ACK exported: %v", err)
				}
			}
			now = in.IssuedAt
			if err := a.Stage(in, ref); !errors.Is(err, ErrPolicy) || r.active {
				t.Fatalf("retry reopened blocked state after clock recovered: %v", err)
			}
		})
	}
}

func mustStage(t *testing.T, a *Adapter, in Intent, b ConfigBinding) {
	t.Helper()
	if err := a.Stage(in, b); err != nil {
		t.Fatal(err)
	}
}

func mustApply(t *testing.T, a *Adapter, k Key) {
	t.Helper()
	if err := a.Apply(k); err != nil {
		t.Fatal(err)
	}
}

func assertRedacted(t *testing.T, err, want error, diagnostic string) {
	t.Helper()
	if !errors.Is(err, want) || strings.Contains(err.Error(), diagnostic) || errors.Unwrap(err) != nil {
		t.Fatal("runtime failure not mapped to a redacted local error")
	}
}
