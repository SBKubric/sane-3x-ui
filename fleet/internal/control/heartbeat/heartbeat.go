// Package heartbeat serves the E02 neutral CH heartbeat only.
package heartbeat

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

const path = "/agent/v1/heartbeat"

var (
	uuid    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	decimal = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

// ResolvePeer authenticates the verified TLS leaf and checks current active
// PENDING_APPROVAL/UNASSIGNED membership against the authoritative repository
// on every request, before any body read. The leaf must map to its immutable
// credential Identity: never substitute the node's latest fence for the one
// bound to the leaf. Success returns verified evidence with no assignment
// fields. Failures use the enrollment authentication, scope, stale-binding or
// unavailable errors; callers must not depend on diagnostic text.
type ResolvePeer func(context.Context, *x509.Certificate) (enrollment.PeerEvidence, error)

// New returns a handler for the neutral POST /agent/v1/heartbeat endpoint.
func New(s *enrollment.Service, resolve ResolvePeer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost || r.URL.Path != path || r.URL.EscapedPath() != path {
			deny(w, enrollment.ErrInvalidSyntax)
			return
		}
		peer, err := authenticate(r, resolve)
		if err != nil {
			deny(w, err)
			return
		}
		if s == nil {
			deny(w, enrollment.ErrUnavailable)
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery || !acceptsJSON(r) {
			deny(w, enrollment.ErrInvalidSyntax)
			return
		}
		target, offer, err := readReport(w, r)
		if err == nil {
			_, err = s.Agent(r.Context(), enrollment.ReportNeutralCapability, target, peer, offer)
		}
		if err != nil {
			deny(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func authenticate(r *http.Request, resolve ResolvePeer) (enrollment.PeerEvidence, error) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 || r.TLS.VerifiedChains[0][0] == nil {
		return enrollment.PeerEvidence{}, enrollment.ErrUnauthenticated
	}
	if resolve == nil {
		return enrollment.PeerEvidence{}, enrollment.ErrUnavailable
	}
	peer, err := resolve(r.Context(), r.TLS.VerifiedChains[0][0])
	switch {
	case errors.Is(err, enrollment.ErrUnauthenticated):
		return enrollment.PeerEvidence{}, enrollment.ErrUnauthenticated
	case errors.Is(err, enrollment.ErrScopeDenied):
		return enrollment.PeerEvidence{}, enrollment.ErrScopeDenied
	case errors.Is(err, enrollment.ErrStaleRevision):
		return enrollment.PeerEvidence{}, enrollment.ErrStaleRevision
	case err != nil:
		return enrollment.PeerEvidence{}, enrollment.ErrUnavailable
	}
	id := peer.Identity
	if !peer.VerifiedMTLS || !uuid.MatchString(id.NodeID) || id.Fingerprint == "" ||
		!uuid.MatchString(id.Incarnation) || !decimal.MatchString(id.Generation) {
		return enrollment.PeerEvidence{}, enrollment.ErrUnauthenticated
	}
	if peer.ChainID != "" || peer.AssignmentID != "" {
		return enrollment.PeerEvidence{}, enrollment.ErrScopeDenied
	}
	return peer, nil
}

func deny(w http.ResponseWriter, err error) {
	status, code, message := http.StatusServiceUnavailable, "UNAVAILABLE", "Service temporarily unavailable"
	switch {
	case errors.Is(err, enrollment.ErrUnauthenticated):
		status, code, message = http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required"
	case errors.Is(err, enrollment.ErrScopeDenied):
		status, code, message = http.StatusForbidden, "SCOPE_DENIED", "Access denied"
	case errors.Is(err, enrollment.ErrInvalidSyntax):
		status, code, message = http.StatusBadRequest, "INVALID_SYNTAX", "Invalid request"
	case errors.Is(err, enrollment.ErrStaleRevision):
		status, code, message = http.StatusConflict, "STALE_REVISION", "Credential binding is stale"
	case errors.Is(err, enrollment.ErrUnsupportedProtocol):
		status, code, message = http.StatusUpgradeRequired, "UNSUPPORTED_PROTOCOL", "No compatible managed protocol version"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	}{code, message, status == http.StatusServiceUnavailable})
}
