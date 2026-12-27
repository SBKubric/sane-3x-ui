package profile

import (
	"errors"
	"testing"
	"time"
)

func TestAbsoluteExpiryDistinguishesNullAndExplicitZero(t *testing.T) {
	t.Run("null preserves non-expiring allow", func(t *testing.T) {
		a, r, in, ref := fixture(t, true)
		decode(t, []byte(`{"ExpiresAt":null}`), &in)
		verifyIntent(t, a, in, ref)
		if got, err := a.Export(in.Key); err != nil || !r.active || got.ProfileDescriptor.ConfigRef != ref.ConfigRef {
			t.Fatalf("null expiry did not preserve eligible ALLOW: %v", err)
		}
	})
	t.Run("explicit zero remains an expired deadline", func(t *testing.T) {
		a, r, in, ref := fixture(t, true)
		decode(t, []byte(`{"ExpiresAt":"0001-01-01T00:00:00Z"}`), &in)
		if err := a.Stage(in, ref); !errors.Is(err, ErrPolicy) {
			t.Fatalf("explicit zero expiry was not denied at stage: %v", err)
		}
		if err := a.Apply(in.Key); !errors.Is(err, ErrPolicy) {
			t.Fatalf("explicit zero expiry did not block apply: %v", err)
		}
		if ack, err := a.Verify(in.Key); ack != (ProfileAck{}) || !errors.Is(err, ErrPolicy) {
			t.Fatalf("explicit zero expiry did not block ACK: %v", err)
		}
		if out, err := a.Export(in.Key); out != (DescriptorProfileAck{}) || !errors.Is(err, ErrPolicy) {
			t.Fatalf("explicit zero expiry did not block export: %v", err)
		}
		if r.active || r.applyCalls != 0 || r.activateCalls != 0 {
			t.Fatal("explicit zero expiry reached the runtime allow path")
		}
		if err := a.Stage(in, ref); !errors.Is(err, ErrPolicy) {
			t.Fatalf("exact retry reopened expired ALLOW: %v", err)
		}
		in.ExpiresAt = nil
		if err := a.Stage(in, ref); !errors.Is(err, ErrConflict) {
			t.Fatalf("same-revision retry removed expired deadline: %v", err)
		}
	})
}

func TestExpiryRetryComparesInstantNotPointerOrLocation(t *testing.T) {
	a, r, in, ref := fixture(t, true)
	deadline := in.ValidUntil.Add(-time.Second)
	in.ExpiresAt = &deadline
	first := verifyIntent(t, a, in, ref)
	a.now = func() time.Time { return first.VerifiedAt.Add(time.Second) }

	retry := in
	sameInstant := deadline.In(time.FixedZone("other-offset", 3600))
	retry.ExpiresAt = &sameInstant
	if ack := verifyIntent(t, a, retry, ref); ack != first || r.applyCalls != 1 || r.verifyCalls != 1 || r.activateCalls != 1 {
		t.Fatal("value-equal retry reapplied, re-verified, or refreshed the ACK")
	}
	later := deadline.Add(time.Second)
	retry.ExpiresAt = &later
	if err := a.Stage(retry, ref); !errors.Is(err, ErrConflict) {
		t.Fatalf("same-revision retry changed deadline: %v", err)
	}
}

func TestStageOwnsExpirySnapshotDespiteCallerAndRuntimeMutations(t *testing.T) {
	for _, source := range []string{"caller", "runtime"} {
		t.Run(source, func(t *testing.T) {
			a, r, in, ref := fixture(t, true)
			now := in.IssuedAt
			a.now = func() time.Time { return now }
			deadline := now.Add(time.Second)
			callerExpiry := deadline
			in.ExpiresAt = &callerExpiry
			mustStage(t, a, in, ref)
			if source == "caller" {
				callerExpiry = in.ValidUntil
			}
			mustApply(t, a, in.Key)
			if r.appliedExpiry == nil || !r.appliedExpiry.Equal(deadline) {
				t.Fatal("apply did not receive the staged deadline")
			}
			if source == "runtime" {
				*r.appliedExpiry = in.ValidUntil
			}
			now = deadline
			if ack, err := a.Verify(in.Key); ack != (ProfileAck{}) || !errors.Is(err, ErrPolicy) || r.active || r.activateCalls != 0 {
				t.Fatalf("mutated expiry extended ALLOW: %v", err)
			}
		})
	}
}

func TestAbsoluteExpiryIsRecheckedAtApplyVerifyAndExport(t *testing.T) {
	for _, step := range []string{"apply", "verify", "export"} {
		t.Run(step, func(t *testing.T) {
			a, r, in, ref := fixture(t, true)
			now := in.IssuedAt
			a.now = func() time.Time { return now }
			deadline := now.Add(time.Second)
			in.ExpiresAt = &deadline
			mustStage(t, a, in, ref)
			if step != "apply" {
				mustApply(t, a, in.Key)
			}
			if step == "export" {
				if _, err := a.Verify(in.Key); err != nil || !r.active {
					t.Fatalf("verify before expiry: %v", err)
				}
			}
			now = deadline
			switch step {
			case "apply":
				if err := a.Apply(in.Key); !errors.Is(err, ErrPolicy) || r.applyCalls != 0 {
					t.Fatalf("apply at expiry: %v", err)
				}
			case "verify":
				if ack, err := a.Verify(in.Key); ack != (ProfileAck{}) || !errors.Is(err, ErrPolicy) || r.verifyCalls != 0 {
					t.Fatalf("verify at expiry: %v", err)
				}
			case "export":
				if out, err := a.Export(in.Key); out != (DescriptorProfileAck{}) || !errors.Is(err, ErrPolicy) {
					t.Fatalf("export at expiry: %v", err)
				}
			}
			if r.active {
				t.Fatal("expired runtime retained access")
			}
		})
	}
}
