package heartbeat_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
)

func assertDenial(t *testing.T, w *httptest.ResponseRecorder, code string) {
	t.Helper()
	var registry map[string]int
	data, err := os.ReadFile("../../../contracts/v1/errors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &registry); err != nil {
		t.Fatal(err)
	}
	if registry[code] == 0 || w.Code != registry[code] ||
		w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("expected %s (%d), no-store and JSON; got %d %v %q", code, registry[code], w.Code, w.Header(), w.Body)
	}
	messages := map[string]string{
		"INVALID_SYNTAX": "Invalid request", "UNAUTHENTICATED": "Authentication required",
		"SCOPE_DENIED": "Access denied", "STALE_REVISION": "Credential binding is stale",
		"UNSUPPORTED_PROTOCOL": "No compatible managed protocol version", "UNAVAILABLE": "Service temporarily unavailable",
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != 3 || got["code"] != code ||
		got["message"] != messages[code] || got["retryable"] != (code == "UNAVAILABLE") {
		t.Fatalf("expected fixed, closed C0 error for %s; got %q (%v)", code, w.Body, err)
	}
}

type readSpy struct {
	reads int
	read  func([]byte) (int, error)
}

func (s *readSpy) Read(p []byte) (int, error) {
	s.reads++
	return s.read(p)
}

func (*readSpy) Close() error { return nil }

func TestAuthenticationDenialsNeverReadBody(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		alter      func(*http.Request, *enrollment.PeerEvidence)
		resolveErr error
		calls      int
	}{
		{name: "headers are not credentials", code: "UNAUTHENTICATED", alter: func(r *http.Request, _ *enrollment.PeerEvidence) { r.TLS = nil }},
		{name: "presented leaf is not verified", code: "UNAUTHENTICATED", alter: func(r *http.Request, _ *enrollment.PeerEvidence) { r.TLS.VerifiedChains = nil }},
		{name: "empty verified chain", code: "UNAUTHENTICATED", alter: func(r *http.Request, _ *enrollment.PeerEvidence) { r.TLS.VerifiedChains = [][]*x509.Certificate{{}} }},
		{name: "missing verified leaf", code: "UNAUTHENTICATED", alter: func(r *http.Request, _ *enrollment.PeerEvidence) { r.TLS.VerifiedChains[0][0] = nil }},
		{name: "unknown or revoked membership", code: "UNAUTHENTICATED", resolveErr: enrollment.ErrUnauthenticated, calls: 1},
		{name: "assigned membership", code: "SCOPE_DENIED", resolveErr: enrollment.ErrScopeDenied, calls: 1},
		{name: "stale membership", code: "STALE_REVISION", resolveErr: enrollment.ErrStaleRevision, calls: 1},
		{name: "owner unavailable", code: "UNAVAILABLE", resolveErr: enrollment.ErrUnavailable, calls: 1},
		{name: "internal resolver diagnostics", code: "UNAVAILABLE", resolveErr: errors.New("synthetic internal details"), calls: 1},
		{name: "resolver cannot decide compatibility", code: "UNAVAILABLE", resolveErr: enrollment.ErrUnsupportedProtocol, calls: 1},
		{name: "resolver returned unverified evidence", code: "UNAUTHENTICATED", calls: 1, alter: func(_ *http.Request, p *enrollment.PeerEvidence) { p.VerifiedMTLS = false }},
		{name: "resolver returned incomplete identity", code: "UNAUTHENTICATED", calls: 1, alter: func(_ *http.Request, p *enrollment.PeerEvidence) { p.Identity.Generation = "" }},
		{name: "resolver returned assignment scope", code: "SCOPE_DENIED", calls: 1, alter: func(_ *http.Request, p *enrollment.PeerEvidence) { p.AssignmentID = "assigned" }},
		{name: "resolver returned chain scope", code: "SCOPE_DENIED", calls: 1, alter: func(_ *http.Request, p *enrollment.PeerEvidence) { p.ChainID = "assigned" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, peer, leaf := newFixture()
			r := newRequest("", leaf)
			r.TLS.PeerCertificates = []*x509.Certificate{leaf}
			r.Header.Set("X-Forwarded-Client-Cert", "synthetic forwarded certificate")
			r.Header.Set("X-Node-Id", nodeID)
			r.Header.Set("Authorization", "Bearer synthetic-not-a-credential")
			// These defects must not win over authentication/scope denial.
			r.URL.RawQuery = "ignored=1"
			r.Header.Set("Content-Type", "text/plain")
			r.Header.Set("Content-Encoding", "gzip")
			r.ContentLength = 1 << 20
			spy := &readSpy{read: func([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }}
			r.Body = spy
			if tc.alter != nil {
				tc.alter(r, &peer)
			}
			calls := 0
			h := heartbeat.New(enrollment.New(repo, nil), func(context.Context, *x509.Certificate) (enrollment.PeerEvidence, error) {
				calls++
				if tc.resolveErr != nil {
					return enrollment.PeerEvidence{}, fmt.Errorf("private fixture context: %w", tc.resolveErr)
				}
				return peer, nil
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			assertDenial(t, w, tc.code)
			if spy.reads != 0 || calls != tc.calls || repo.reads != 0 {
				t.Fatalf("body reads=%d; resolver calls=%d, want %d; final repo reads=%d", spy.reads, calls, tc.calls, repo.reads)
			}
		})
	}
}

func TestAgentRechecksAfterBodyRead(t *testing.T) {
	wire := loadCHRequests(t).Valid["PendingHeartbeatRequest"].Wire
	// This would be 426 if membership did not change during the read.
	wire = strings.Replace(wire, `["1"]`, `["2"]`, 1)
	for _, tc := range []struct {
		name, code string
		change     func(*repository)
	}{
		{"revoked", "UNAUTHENTICATED", func(r *repository) { r.record.Active = false }},
		{"assigned", "SCOPE_DENIED", func(r *repository) { r.record.Status = "ASSIGNED" }},
		{"generation advanced", "STALE_REVISION", func(r *repository) { r.record.Current.Generation = "2" }},
		{"incarnation changed", "STALE_REVISION", func(r *repository) { r.record.Current.Incarnation = "d0000000-0000-4000-8000-000000000008" }},
		{"owner read failed", "UNAVAILABLE", func(r *repository) { r.err = errors.New("private repository details") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, peer, leaf := newFixture()
			r := newRequest(wire, leaf)
			reader := strings.NewReader(wire)
			resolved := false
			r.Body = &readSpy{read: func(p []byte) (int, error) {
				if !resolved || repo.reads != 0 {
					t.Fatal("body must be read after resolution and before the final repository read")
				}
				tc.change(repo)
				return reader.Read(p)
			}}
			h := heartbeat.New(enrollment.New(repo, nil), func(context.Context, *x509.Certificate) (enrollment.PeerEvidence, error) {
				resolved = true
				return peer, nil
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			assertDenial(t, w, tc.code)
			if repo.reads != 1 {
				t.Fatalf("expected one authoritative recheck, got %d reads", repo.reads)
			}
		})
	}
}

func TestForeignNodeDeniedBeforeCompatibility(t *testing.T) {
	wire := loadCHRequests(t).Valid["PendingHeartbeatRequest"].Wire
	wire = strings.Replace(wire, `["1"]`, `["2"]`, 1)
	for _, tc := range []struct {
		node, code string
		reads      int
	}{
		{nodeID, "UNSUPPORTED_PROTOCOL", 1},
		{"d0000000-0000-4000-8000-000000000006", "SCOPE_DENIED", 0},
	} {
		t.Run(tc.code, func(t *testing.T) {
			repo, peer, leaf := newFixture()
			r := newRequest(strings.Replace(wire, nodeID, tc.node, 1), leaf)
			w := httptest.NewRecorder()
			heartbeat.New(enrollment.New(repo, nil), fixedPeer(peer)).ServeHTTP(w, r)
			assertDenial(t, w, tc.code)
			if repo.reads != tc.reads {
				t.Fatalf("expected %d authoritative reads, got %d", tc.reads, repo.reads)
			}
		})
	}
}
