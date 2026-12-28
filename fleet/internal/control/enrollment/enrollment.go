// Package enrollment implements the local E02 neutral enrollment lifecycle.
// Its inputs are in-process values, not transport DTOs or credential verifiers.
package enrollment

import (
	"context"
	"errors"
	"regexp"
	"time"
)

var (
	ErrUnauthenticated = errors.New("UNAUTHENTICATED")
	ErrScopeDenied     = errors.New("SCOPE_DENIED")
	ErrConflict        = errors.New("CONFLICT")
	ErrStaleRevision   = errors.New("STALE_REVISION")
	ErrUnavailable     = errors.New("UNAVAILABLE")
)

type Status string

const (
	PendingApproval Status = "PENDING_APPROVAL"
	Unassigned      Status = "UNASSIGNED"
)

// State is a redacted local receipt, not a CT Node DTO.
type State struct {
	NodeID   string
	Status   Status
	Revision uint64
}

// Identity holds a verified, neutral binding. The fingerprint is a non-secret
// identifier, not a credential. Generation is a canonical C0 decimal string.
type Identity struct {
	NodeID, Fingerprint, Incarnation, Generation string
}

// TLSEvidence is the bootstrap verifier's server TLS result, not an assertion
// that a socket was encrypted, a proxy header, or a flag from an enroll body.
type TLSEvidence struct {
	Attempt        string
	VerifiedServer bool
}

// CSREvidence is the CSR verifier's proof-of-possession result with a
// server-resolved identity and fence, not fields extracted from an unverified CSR.
type CSREvidence struct {
	Attempt  string
	Verified bool
	Identity Identity
}

// InviteEvidence records trusted invite resolution and proof for this attempt.
// InviteID is a non-secret key resolved by the verifier, not a token or client
// claim. Resolution alone does not establish possession (Verified).
type InviteEvidence struct {
	Attempt, InviteID string
	Verified          bool
}

// EnrollmentEvidence joins independently verified facts by a trusted,
// per-attempt correlation ID. Callers must never decode this from input or
// rebind evidence from another exchange to the current attempt.
type EnrollmentEvidence struct {
	TLS   TLSEvidence
	CSR   CSREvidence
	Proof InviteEvidence
}

type Service struct {
	repo Repository
	now  func() time.Time
}

// New accepts the owner repository and its trusted, nonblocking clock.
func New(repo Repository, now func() time.Time) *Service {
	return &Service{repo: repo, now: now}
}

func (s *Service) Enroll(ctx context.Context, nodeID string, e EnrollmentEvidence) (State, error) {
	if e.Proof.InviteID == "" {
		return State{}, ErrUnauthenticated
	}
	if !e.TLS.VerifiedServer || !e.CSR.Verified || e.TLS.Attempt == "" ||
		e.TLS.Attempt != e.CSR.Attempt || e.TLS.Attempt != e.Proof.Attempt ||
		!e.CSR.Identity.valid() || e.CSR.Identity.NodeID != nodeID {
		if !e.Proof.Verified {
			return State{}, ErrUnauthenticated
		}
		return State{}, ErrScopeDenied
	}

	var state State
	err := s.transact(ctx, func(tx Tx) error {
		i, found, err := tx.Invite(e.Proof.InviteID)
		if err != nil {
			return ErrUnavailable
		}
		if !found || i.Consumed || i.Revoked || i.ExpiresAt.IsZero() ||
			(!e.Proof.Verified && i.NodeID != nodeID) {
			return ErrUnauthenticated
		}
		if s.now == nil {
			return ErrUnavailable
		}
		if i.NodeID != nodeID || !e.Proof.Verified {
			// C0: resolved, live, same-node invite authority without proof is
			// scope-denied. Do not look up the node or disclose its state.
			if now := s.now(); now.IsZero() || !now.Before(i.ExpiresAt) {
				return ErrUnauthenticated
			}
			return ErrScopeDenied
		}
		_, exists, err := tx.Node(nodeID)
		if err != nil {
			return ErrUnavailable
		}
		// Sample under the transaction after the relevant reads/locks.
		if now := s.now(); now.IsZero() || !now.Before(i.ExpiresAt) {
			return ErrUnauthenticated
		}
		if exists {
			return ErrConflict
		}
		state = State{NodeID: nodeID, Status: PendingApproval, Revision: 1}
		if err := tx.ConsumeInvite(e.Proof.InviteID); err != nil {
			return ErrUnavailable
		}
		if err := tx.PutNode(NodeRecord{State: state, Enrolled: e.CSR.Identity, Current: e.CSR.Identity, Active: true}); err != nil {
			return ErrUnavailable
		}
		return nil
	})
	if err != nil {
		return State{}, err
	}
	return state, nil
}

func (s *Service) transact(ctx context.Context, apply func(Tx) error) error {
	if s == nil || s.repo == nil {
		return ErrUnavailable
	}
	var called bool
	var decision error
	err := s.repo.Transact(ctx, func(tx Tx) error {
		called = true
		decision = apply(tx)
		return decision
	})
	if called && err == decision {
		return decision
	}
	// Never forward adapter diagnostics (e.g. SQL or credential context).
	return ErrUnavailable
}

var (
	uuid    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	decimal = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

func (i Identity) valid() bool {
	return uuid.MatchString(i.NodeID) && i.Fingerprint != "" && uuid.MatchString(i.Incarnation) && decimal.MatchString(i.Generation)
}
