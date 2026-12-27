package profileack_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/profileack"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

func TestWireFences(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
		want                error
	}{
		{"foreign assignment", `"scopeId":"ce000000-0000-4000-8000-000000000030"`, `"scopeId":"cf000000-0000-4000-8000-000000000030"`, profileack.ErrScopeDenied},
		{"foreign chain", `"chainId":"ce000000-0000-4000-8000-000000000004"`, `"chainId":"cf000000-0000-4000-8000-000000000004"`, profileack.ErrScopeDenied},
		{"foreign profile", `"profileId":"ce000000-0000-4000-8000-000000000008"`, `"profileId":"cf000000-0000-4000-8000-000000000008"`, profileack.ErrScopeDenied},
		{"foreign subscription", `"subscriptionId":"ce000000-0000-4000-8000-000000000002"`, `"subscriptionId":"cf000000-0000-4000-8000-000000000002"`, profileack.ErrScopeDenied},
		{"unknown operation", "ce000000-0000-4000-8000-000000000031", "cf000000-0000-4000-8000-000000000093", profileack.ErrScopeDenied},
		{"foreign subscription operation", "ce000000-0000-4000-8000-000000000031", "cf000000-0000-4000-8000-000000000094", profileack.ErrScopeDenied},
		{"foreign profile operation", "ce000000-0000-4000-8000-000000000031", "cf000000-0000-4000-8000-000000000095", profileack.ErrScopeDenied},
		{"superseded in-scope operation", "ce000000-0000-4000-8000-000000000031", "cf000000-0000-4000-8000-000000000096", profileack.ErrStaleRevision},
		{"other incarnation", "ce000000-0000-4000-8000-000000000006", "cf000000-0000-4000-8000-000000000006", profileack.ErrStaleRevision},
		{"assignment desired", `"desiredGeneration":"12"`, `"desiredGeneration":"11"`, profileack.ErrStaleRevision},
		{"assignment applied", `"appliedGeneration":"12"`, `"appliedGeneration":"11"`, profileack.ErrStaleRevision},
		{"profile desired", `"desiredProfileGeneration":"1"`, `"desiredProfileGeneration":"12"`, profileack.ErrStaleRevision},
		{"profile applied", `"appliedProfileGeneration":"1"`, `"appliedProfileGeneration":"0"`, profileack.ErrStaleRevision},
		{"CE only reissue", `"desiredRevision":"21"`, `"desiredRevision":"20"`, profileack.ErrStaleRevision},
		{"CT document", `"documentRevision":"18"`, `"documentRevision":"17"`, profileack.ErrStaleRevision},
		{"CT topology", `"topologyRevision":"2"`, `"topologyRevision":"1"`, profileack.ErrStaleRevision},
		{"pre-issuance", "2026-12-24T11:00:00Z", "2026-12-24T10:59:58Z", profileack.ErrStaleRevision},
		{"zero verification instant", "2026-12-24T11:00:00Z", "0001-01-01T00:00:00Z", profileack.ErrStaleRevision},
		{"future by one nanosecond", "2026-12-24T11:00:00Z", "2026-12-24T11:10:00.000000001Z", profileack.ErrStaleRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, descriptor := range []bool{false, true} {
				e, _ := evidence(t)
				w := ackFor(t, descriptor)
				if !descriptor {
					e.Negotiation = negotiation(t, baseCase, e.Assignment)
				}
				reject(t, replace(t, w, tc.before, tc.after), e, tc.want)
			}
		})
	}
}

func TestOwnerFences(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*profileack.Evidence)
		want   error
	}{
		{"unauthenticated", func(e *profileack.Evidence) { e.Authenticated = false }, profileack.ErrUnauthenticated},
		{"wrong real", func(e *profileack.Evidence) { e.Assignment.NodeID = e.Assignment.ChainID }, profileack.ErrScopeDenied},
		{"withdrawn assignment", func(e *profileack.Evidence) { e.Assignment = profileack.Assignment{} }, profileack.ErrScopeDenied},
		{"pending real", func(e *profileack.Evidence) { e.Assignment.Status = "PENDING_APPROVAL" }, profileack.ErrScopeDenied},
		{"invalid authorized profile role", func(e *profileack.Evidence) {
			e.Current.Scope.Role = ""
			changeIssued(e, func(i *profileack.IssuedOperation) { i.Scope.Role = "" })
		}, profileack.ErrScopeDenied},
		{"other entitlement subscription", func(e *profileack.Evidence) { e.Entitlement.SubscriptionID = e.Current.Scope.ProfileID }, profileack.ErrScopeDenied},
		{"missing issued operation", func(e *profileack.Evidence) { e.Issued = nil }, profileack.ErrScopeDenied},
		{"wrong issued node", func(e *profileack.Evidence) {
			changeIssued(e, func(i *profileack.IssuedOperation) { i.Fence.NodeID = i.Scope.ChainID })
		}, profileack.ErrScopeDenied},
		{"wrong issued profile role", func(e *profileack.Evidence) {
			changeIssued(e, func(i *profileack.IssuedOperation) { i.Scope.Role = "DEFAULT" })
		}, profileack.ErrScopeDenied},
		{"owner moved generation after issuance", func(e *profileack.Evidence) {
			e.Assignment.AssignmentGeneration = "13"
			e.Negotiation.Assignment = e.Assignment
		}, profileack.ErrStaleRevision},
		{"owner changed incarnation after issuance", func(e *profileack.Evidence) {
			e.Assignment.AgentIncarnation = otherID
			e.Negotiation.Assignment = e.Assignment
		}, profileack.ErrStaleRevision},
		{"new CE profile generation", func(e *profileack.Evidence) { e.Current.Fence.ProfileGeneration = "2" }, profileack.ErrStaleRevision},
		{"new CE revocation revision", func(e *profileack.Evidence) { e.Current.Fence.RevocationRevision = "12" }, profileack.ErrStaleRevision},
		{"new entitlement revision", func(e *profileack.Evidence) { e.Entitlement.EntitlementRevision = "9" }, profileack.ErrStaleRevision},
		{"unknown revocation revision", func(e *profileack.Evidence) {
			e.Current.Fence.RevocationRevision = ""
			changeIssued(e, func(i *profileack.IssuedOperation) { i.Fence.RevocationRevision = "" })
		}, profileack.ErrStaleRevision},
		{"tombstone with retained old ALLOW", func(e *profileack.Evidence) { e.Current.Kind = "TOMBSTONE" }, profileack.ErrStaleRevision},
		{"owner DENY without waiting for local revoke", func(e *profileack.Evidence) { e.Current.Access = "DENY" }, profileack.ErrStaleRevision},
		{"no trusted clock", func(e *profileack.Evidence) { e.Now = time.Time{} }, profileack.ErrStaleRevision},
		{"missing issuance time", func(e *profileack.Evidence) {
			changeIssued(e, func(i *profileack.IssuedOperation) { i.IssuedAt = time.Time{} })
		}, profileack.ErrStaleRevision},
		{"ACK deadline is exclusive", func(e *profileack.Evidence) { e.Now = e.Issued[e.Current.Fence.OperationID].ValidUntil }, profileack.ErrStaleRevision},
		{"no verified local outcome", func(e *profileack.Evidence) { e.LocalOutcome = nil }, profileack.ErrConflict},
		{"proof for another scope", func(e *profileack.Evidence) { e.LocalOutcome.Scope.Role = "DEFAULT" }, profileack.ErrConflict},
		{"proof for another fence", func(e *profileack.Evidence) { e.LocalOutcome.Fence.ProfileGeneration = "2" }, profileack.ErrConflict},
		{"proof for another access", func(e *profileack.Evidence) { e.LocalOutcome.Access = "DENY" }, profileack.ErrConflict},
		{"missing proof cannot mask a foreign scope", func(e *profileack.Evidence) {
			e.LocalOutcome = nil
			changeIssued(e, func(i *profileack.IssuedOperation) { i.Scope.ProfileID = otherID })
		}, profileack.ErrScopeDenied},
		{"missing proof cannot mask a stale fence", func(e *profileack.Evidence) {
			e.LocalOutcome = nil
			e.Current.Fence.RevocationRevision = "12"
		}, profileack.ErrStaleRevision},
		{"missing proof cannot mask an invalid clock", func(e *profileack.Evidence) {
			e.LocalOutcome = nil
			e.Now = time.Time{}
		}, profileack.ErrStaleRevision},
		{"disabled", func(e *profileack.Evidence) { e.Entitlement.Enabled = false }, profileack.ErrConflict},
		{"zero quota", func(e *profileack.Evidence) { e.Entitlement.QuotaBytes = "0" }, profileack.ErrConflict},
		{"positive quota with exhaustion", func(e *profileack.Evidence) {
			e.Entitlement.QuotaBytes = "7"
			e.Entitlement.DisableReasons = []string{"QUOTA_EXHAUSTED"}
		}, profileack.ErrConflict},
		{"absolute expiry at owner now", func(e *profileack.Evidence) { e.Entitlement.ExpiresAt = &e.Now }, profileack.ErrConflict},
		{"year-one expiry is present not unlimited", func(e *profileack.Evidence) { e.Entitlement.ExpiresAt = new(time.Time) }, profileack.ErrConflict},
		{"unresolved deferred ALLOW", func(e *profileack.Evidence) { e.Entitlement.PendingDurationMs = "2000" }, profileack.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, descriptor := range []bool{false, true} {
				e, _ := evidence(t)
				if !descriptor {
					e.Negotiation = negotiation(t, baseCase, e.Assignment)
				}
				tc.change(&e)
				reject(t, ackFor(t, descriptor), e, tc.want)
			}
		})
	}
}

const otherID = "cf000000-0000-4000-8000-000000000099"

func TestBindingMustStillBeActiveAndIssued(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*profileack.Evidence) string // use this ref in the ACK, or preserve the fixture ref
		want   error
	}{
		{"unknown ref before otherwise stale document", func(e *profileack.Evidence) string { return otherID }, profileack.ErrScopeDenied},
		{"foreign bound ref before otherwise stale document", func(e *profileack.Evidence) string { return "cf000000-0000-4000-8000-000000000091" }, profileack.ErrScopeDenied},
		{"old ref within scope", func(e *profileack.Evidence) string { return "cf000000-0000-4000-8000-000000000083" }, profileack.ErrStaleRevision},
		{"withdrawn current ref with historical binding", func(e *profileack.Evidence) string { e.Current.ConfigRef = ""; return "" }, profileack.ErrStaleRevision},
		{"removed binding", func(e *profileack.Evidence) string { delete(e.Bindings, e.Current.ConfigRef); return "" }, profileack.ErrScopeDenied},
		{"old binding fence for same ref", func(e *profileack.Evidence) string {
			b := e.Bindings[e.Current.ConfigRef]
			b.Fence.DocumentRevision = "17"
			e.Bindings[e.Current.ConfigRef] = b
			return ""
		}, profileack.ErrStaleRevision},
		{"current ref not issued even with same scope and fence", func(e *profileack.Evidence) string {
			e.Bindings[otherID] = feed.Binding{Scope: e.Current.Scope, Fence: e.Current.Fence}
			e.Current.ConfigRef = otherID
			return otherID
		}, profileack.ErrStaleRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := evidence(t)
			initial := e.Current.ConfigRef
			w := ackFor(t, true)
			if ref := tc.change(&e); ref != "" {
				w = replace(t, w, initial, ref)
			}
			reject(t, w, e, tc.want)
			if tc.want == profileack.ErrScopeDenied {
				reject(t, replace(t, w, `"documentRevision":"18"`, `"documentRevision":"17"`), e, tc.want)
			}
		})
	}
	for before, after := range map[string]string{`"protocol":"AWG"`: `"protocol":"WG"`, `"role":"ROUTE"`: `"role":"DEFAULT"`} {
		e, _ := evidence(t)
		reject(t, replace(t, ackFor(t, true), before, after), e, profileack.ErrScopeDenied)
	}
}

func TestVerificationTimeEndpointsAreInclusive(t *testing.T) {
	e, want := evidence(t)
	e.Now = want.VerifiedAt
	changeIssued(&e, func(i *profileack.IssuedOperation) { i.IssuedAt = e.Now })
	got, err := profileack.Accept(ackFor(t, true), e)
	if err != nil || got == nil || *got != want {
		t.Fatalf("expected the exact outcome at both inclusive boundaries: %v", err)
	}
}

func changeIssued(e *profileack.Evidence, change func(*profileack.IssuedOperation)) {
	key := e.Current.Fence.OperationID
	i := e.Issued[key]
	change(&i)
	e.Issued[key] = i
}

func ackFor(t *testing.T, descriptor bool) []byte {
	t.Helper()
	if descriptor {
		return golden(t, "cf/wire.golden.json", "extended-allow-ack")
	}
	return golden(t, "ce/entitlement.golden.json", "real-profile-ack")
}

func reject(t *testing.T, wire []byte, e profileack.Evidence, want error) {
	t.Helper()
	if got, err := profileack.Accept(wire, e); got != nil || err != want {
		t.Fatalf("expected %v and no receipt; got %v, has receipt %t", want, err, got != nil)
	}
}

func replace(t *testing.T, wire []byte, before, after string) []byte {
	t.Helper()
	if !bytes.Contains(wire, []byte(before)) {
		t.Fatalf("fixture mutation target missing: %s", before)
	}
	return bytes.Replace(wire, []byte(before), []byte(after), 1)
}
