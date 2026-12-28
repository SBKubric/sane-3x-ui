//go:build fleet_neutral_handoff

package neutralhandoff_test

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/localneutral"
)

const (
	nodeID               = "d0000000-0000-4000-8000-000000000003"
	foreignNodeID        = "d0000000-0000-4000-8000-000000000004"
	incarnation          = "d0000000-0000-4000-8000-000000000005"
	successorIncarnation = "d0000000-0000-4000-8000-000000000006"
	foreignIncarnation   = "d0000000-0000-4000-8000-000000000007"
	unsupported          = "912345678123456789"
)

func TestNeutralReport(t *testing.T) {
	f := newFixture(t)
	s := f.serve(t, nil)
	c := s.client(t, f.agentTLS)

	// The actual agent must encode a valid CH report even with nil Go slices.
	ctx, cancel := requestContext(t)
	defer cancel()
	if err := neutral.Report(ctx, s.origin, f.agentTLS, nodeID, neutral.Offer{ProtocolVersions: []string{"1"}}); err != nil {
		t.Fatalf("real agent report from PENDING_APPROVAL: %v", err)
	}
	if s.requests.Load() != 1 || s.resolved.Load() != 1 || s.bodyReads.Load() != 1 {
		t.Fatal("real agent report did not traverse the verified server, resolver and body reader exactly once")
	}
	f.assertPending(t)

	state, err := f.service.Approve(t.Context(), nodeID,
		enrollment.ApprovalGuard{Identity: f.identity, Revision: f.pending.Revision},
		enrollment.ApprovalAuthority{Authenticated: true, CSRFValid: true, Role: "operator", AllowedNodeID: nodeID})
	if err != nil || state.Status != enrollment.Unassigned {
		t.Fatalf("fixture approval did not produce UNASSIGNED: state=%+v err=%v", state, err)
	}
	want := enrollment.NodeRecord{State: state, Active: true, Enrolled: f.identity, Current: f.identity}
	assertOK(t, c.report(t, neutralBody(nodeID, "1")))
	if got := f.record(t); got != want {
		t.Fatal("heartbeat changed the unassigned binding")
	}
}

func TestForeignNodeBeforeCompatibility(t *testing.T) {
	f := newFixture(t)
	s := f.serve(t, nil)
	c := s.client(t, f.agentTLS)
	assertOK(t, c.report(t, neutralBody(nodeID, "1")))
	assertOK(t, s.client(t, f.foreignTLS).report(t, neutralBody(foreignNodeID, "1")))

	// B is an existing, active neutral node. A's verified leaf and offer are
	// identical for both denials; only the body target changes.
	assertDenial(t, c.report(t, neutralBody(foreignNodeID, unsupported)), http.StatusForbidden, "SCOPE_DENIED")
	assertDenial(t, c.report(t, neutralBody(nodeID, unsupported)), http.StatusUpgradeRequired, "UNSUPPORTED_PROTOCOL")
	f.assertPending(t)
}

func TestRevocationOnNextRequest(t *testing.T) {
	f := newFixture(t)
	s := f.serve(t, nil)
	c := s.client(t, f.agentTLS)
	body := neutralBody(nodeID, "1")
	assertOK(t, c.report(t, body))

	// Leave the certificate trusted at TLS level and registered to the same
	// identity. Only the repository's authority changes, with no server restart.
	f.change(t, func(n *enrollment.NodeRecord) { n.Active = false })
	assertDenial(t, c.report(t, body), http.StatusUnauthorized, "UNAUTHENTICATED")
	if s.bodyReads.Load() != 1 {
		t.Fatal("revoked peer reached the handler body reader")
	}
	if n := f.record(t); n.Active || n.Current != f.identity || n.Enrolled != f.identity {
		t.Fatal("revocation must not rebind the certificate or be undone by a report")
	}
	ctx, cancel := requestContext(t)
	defer cancel()
	if err := neutral.Report(ctx, s.origin, f.agentTLS, nodeID, neutral.Offer{ProtocolVersions: []string{"1"}}); err == nil {
		t.Fatal("real agent treated a revoked peer's report as accepted")
	}
	if s.requests.Load() != 3 || s.bodyReads.Load() != 1 {
		t.Fatal("real agent did not reach the same pre-body revocation check exactly once")
	}
	assertOK(t, s.client(t, f.foreignTLS).report(t, neutralBody(foreignNodeID, "1")))
}

func TestRejectsOldCredentialFence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance func(*enrollment.Identity)
	}{
		{"generation", func(id *enrollment.Identity) { id.Generation = "8" }},
		{"incarnation", func(id *enrollment.Identity) { id.Incarnation = successorIncarnation }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.serve(t, nil)
			c := s.client(t, f.agentTLS)
			body := neutralBody(nodeID, "1")
			assertOK(t, c.report(t, body))
			want := f.record(t)
			tc.advance(&want.Current)
			// Update just one fence. Do not mask the stale error with a
			// different fingerprint, inactive node, or reassigned old leaf.
			f.change(t, func(n *enrollment.NodeRecord) { n.Current = want.Current })
			assertDenial(t, c.report(t, body), http.StatusConflict, "STALE_REVISION")
			if s.bodyReads.Load() != 1 || f.record(t) != want {
				t.Fatal("stale peer reached body parsing or altered the new fence")
			}
		})
	}
}

func TestAssignedBindingDeniedBeforeBody(t *testing.T) {
	f := newFixture(t)
	s := f.serve(t, nil)
	f.change(t, func(n *enrollment.NodeRecord) { n.Status = "ASSIGNED" })
	assertDenial(t, s.client(t, f.agentTLS).report(t, "{"), http.StatusForbidden, "SCOPE_DENIED")
	if s.bodyReads.Load() != 0 {
		t.Fatal("assigned peer reached the neutral body reader")
	}
}

func TestRevocationBetweenResolverAndAgent(t *testing.T) {
	f := newFixture(t)
	s := f.serve(t, func() error {
		// This runs when the HTTP handler gets the first body bytes, after
		// successful peer resolution but before Agent can use the offer.
		return f.repo.change(nodeID, func(n *enrollment.NodeRecord) { n.Active = false })
	})
	assertDenial(t, s.client(t, f.agentTLS).report(t, neutralBody(nodeID, "1")), http.StatusUnauthorized, "UNAUTHENTICATED")
	if s.resolved.Load() != 1 || s.bodyReads.Load() != 1 || f.record(t).Active {
		t.Fatal("control did not revoke the already-resolved peer during body parsing")
	}
}

func TestUnregisteredTrustedLeaf(t *testing.T) {
	f := newFixture(t)
	s := f.serve(t, nil)
	// Signed by the same client CA and with the same subject as the registered
	// client, but different DER/key and no independent registry entry.
	assertDenial(t, s.client(t, f.unregisteredTLS).report(t, neutralBody(nodeID, "1")), http.StatusUnauthorized, "UNAUTHENTICATED")
	if s.requests.Load() != 1 || s.resolved.Load() != 0 || s.bodyReads.Load() != 0 {
		t.Fatal("TLS-valid, unregistered leaf must reach HTTP but not gain identity or reach parsing")
	}
	f.assertPending(t)
}

func TestUntrustedAndMissingClientLeafFailTLS(t *testing.T) {
	f := newFixture(t)
	s := f.serve(t, nil)
	body := neutralBody(nodeID, "1")
	assertOK(t, s.client(t, f.agentTLS).report(t, body))

	for _, tc := range []struct {
		name string
		cfg  *tls.Config
	}{
		{"untrusted", f.rogueTLS},
		{"missing", f.noCertTLS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A TLS 1.3 client may observe the alert on the first read,
			// after its local handshake completes. Do not write HTTP bytes
			// while the server is still checking the client certificate.
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: requestTimeout}, "tcp4", s.addr, tc.cfg)
			if err == nil {
				defer conn.Close()
				if e := conn.SetReadDeadline(time.Now().Add(requestTimeout)); e != nil {
					t.Fatal(e)
				}
				var probe [1]byte
				var n int
				n, err = conn.Read(probe[:])
				if n != 0 {
					t.Fatal("TLS rejection must not generate HTTP bytes")
				}
			}
			// Require a remote TLS alert, not a dial error or deadline.
			var op *net.OpError
			if !errors.As(err, &op) || op.Op != "remote error" {
				t.Fatalf("expected TLS peer alert before HTTP: %v", err)
			}
			if s.requests.Load() != 1 || s.resolved.Load() != 1 || s.bodyReads.Load() != 1 {
				t.Fatal("failed client verification reached HTTP")
			}
		})
	}
}

func neutralBody(node, version string) string {
	return fmt.Sprintf(`{"nodeId":%q,"offer":{"protocolVersions":[%q],"capabilities":[],"protocols":[]}}`, node, version)
}

func assertOK(t *testing.T, got wireResponse) {
	t.Helper()
	if got.status != http.StatusNoContent || len(got.body) != 0 || got.cache != "no-store" {
		t.Fatalf("want empty HTTP 204 with no-store (no ACK), got status=%d bodyBytes=%d cache=%q", got.status, len(got.body), got.cache)
	}
}

func assertDenial(t *testing.T, got wireResponse, status int, code string) {
	t.Helper()
	if got.status != status || got.cache != "no-store" {
		t.Fatalf("want HTTP %d %s with no-store, got status=%d cache=%q", status, code, got.status, got.cache)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(got.body, &fields); err != nil || len(fields) != 3 {
		t.Fatal("denial is not the closed, redacted C0 error")
	}
	var actual, message string
	var retryable *bool
	if json.Unmarshal(fields["code"], &actual) != nil || actual != code ||
		json.Unmarshal(fields["message"], &message) != nil || strings.TrimSpace(message) == "" ||
		json.Unmarshal(fields["retryable"], &retryable) != nil || retryable == nil {
		t.Fatalf("want C0 error %s with safe message and retryable flag", code)
	}
	for _, v := range []string{nodeID, foreignNodeID, incarnation, successorIncarnation, foreignIncarnation, unsupported, leafSubject} {
		if strings.Contains(message, v) {
			t.Fatal("error message exposed fixture identity or request data")
		}
	}
}
