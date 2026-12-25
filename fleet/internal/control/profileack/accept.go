// Package profileack checks a serialized CE/CF profile ACK against a trusted
// E02 owner view. It neither persists the result nor authorizes publication.
package profileack

import (
	"errors"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

var (
	ErrUnauthenticated        = errors.New("UNAUTHENTICATED")
	ErrScopeDenied            = errors.New("SCOPE_DENIED")
	ErrUnsupportedProtocol    = errors.New("UNSUPPORTED_PROTOCOL")
	ErrRoleCapabilityRequired = errors.New("ROLE_CAPABILITY_REQUIRED")
	ErrInvalidSyntax          = errors.New("INVALID_SYNTAX")
	ErrStaleRevision          = errors.New("STALE_REVISION")
	ErrConflict               = errors.New("CONFLICT")
)

// Assignment is the CT identity and fence, including the inputs to selection.
// This type and the other evidence types are server values, not wire DTOs.
type Assignment struct {
	NodeID, ChainID, AssignmentID, AssignmentGeneration, AgentIncarnation string
	Role, Status                                                          string
}

type IssuedOperation struct {
	Scope                feed.Scope
	Fence                feed.Fence
	Access, ConfigRef    string // ConfigRef is the immutable issued ref, or empty if none was issued.
	IssuedAt, ValidUntil time.Time
}

type CurrentProfile struct {
	Scope                   feed.Scope
	Fence                   feed.Fence
	Kind, Access, ConfigRef string // Empty ConfigRef means there is no active binding.
}

// VerifiedOutcome is an independently verified real-local result. Do not
// construct it from the submitted ACK, a previous receipt, or an EDGE probe.
type VerifiedOutcome struct {
	Scope         feed.Scope
	Fence         feed.Fence
	Access        string
	RuntimeDigest string
	VerifiedAt    time.Time
}

// Evidence is one consistent owner view for this submission, independently
// resolved before Accept (never populated by trusting claims in the ACK).
// Issued is keyed by operation ID, Bindings by config ref; absent records do
// not confer authority. Historical records permit in-scope stale diagnosis.
// The caller must not mutate evidence during acceptance and must recheck the
// owner precondition when committing; this function is not a transaction.
type Evidence struct {
	Authenticated bool // Current mTLS principal; revoked credentials are not authenticated.
	Assignment    Assignment
	Negotiation   Negotiation
	Current       CurrentProfile
	Entitlement   feed.Entitlement
	Issued        map[string]IssuedOperation
	Bindings      map[string]feed.Binding
	Now           time.Time // Owner clock, not the agent timestamp; zero means unknown.

	LocalOutcome *VerifiedOutcome // Required for either variant, including DENY.
}

// Accept returns a feed receipt only for a current, verified ALLOW with a
// descriptor on the negotiated CF variant. (nil, nil) is a valid CE outcome
// without a descriptor (including DENY), not feed evidence. An error never
// returns a receipt or includes request data. A receipt carries the trusted
// runtime outcome only after the body matches it exactly.
func Accept(wire []byte, e Evidence) (*feed.AcceptedAck, error) {
	if !e.Authenticated {
		return nil, ErrUnauthenticated
	}
	p, real, ent := e.Current, e.Assignment, e.Entitlement
	if !real.assignedReal() || real.NodeID != p.Fence.NodeID || real.AssignmentID != p.Fence.AssignmentID ||
		real.ChainID != p.Scope.ChainID || ent.SubscriptionID != p.Scope.SubscriptionID || !profileRole(p.Scope.Role) {
		return nil, ErrScopeDenied
	}
	allowDescriptor, err := e.Negotiation.variant(real, p.Scope.Protocol)
	if err != nil {
		return nil, err
	}
	ack, ok := decodeAck(wire, allowDescriptor)
	if !ok {
		return nil, ErrInvalidSyntax
	}

	issued, ok := e.Issued[ack.operationID]
	if !ok || issued.Scope != p.Scope || issued.Fence.NodeID != real.NodeID || issued.Fence.AssignmentID != real.AssignmentID ||
		ack.assignmentID != real.AssignmentID || ack.chainID != p.Scope.ChainID ||
		ack.profileID != p.Scope.ProfileID || ack.subscriptionID != p.Scope.SubscriptionID {
		return nil, ErrScopeDenied
	}
	d := ack.descriptor
	var binding feed.Binding
	if d != nil {
		binding, ok = e.Bindings[d.ConfigRef]
		if !ok || d.Scope != p.Scope || binding.Scope != p.Scope {
			return nil, ErrScopeDenied
		}
	}

	// Diagnose stale/revoked evidence only once the operation and optional
	// reference have both resolved within the independently authorized scope.
	f := p.Fence
	if issued.Fence != f || real.AssignmentGeneration != f.AssignmentGeneration || real.AgentIncarnation != f.AgentIncarnation ||
		!ack.matchesFence(f) || !decimal(f.EntitlementRevision) || !decimal(f.RevocationRevision) ||
		f.EntitlementRevision != ent.EntitlementRevision || issued.Access != p.Access ||
		(p.Kind == "TOMBSTONE" && ack.access == "ALLOW") {
		return nil, ErrStaleRevision
	}
	if d != nil && (d.ConfigRef != p.ConfigRef || d.ConfigRef != issued.ConfigRef || binding.Fence != f) {
		return nil, ErrStaleRevision
	}
	if e.Now.IsZero() || issued.IssuedAt.IsZero() || ack.verifiedAt.IsZero() || ack.verifiedAt.Before(issued.IssuedAt) ||
		ack.verifiedAt.After(e.Now) || !e.Now.Before(issued.ValidUntil) {
		return nil, ErrStaleRevision
	}
	outcome := e.LocalOutcome
	if outcome == nil || outcome.Scope != p.Scope || outcome.Fence != f || outcome.Access != ack.access ||
		outcome.RuntimeDigest != ack.runtimeDigest || !outcome.VerifiedAt.Equal(ack.verifiedAt) ||
		ack.access != p.Access || (p.Kind != "PROFILE" && p.Kind != "TOMBSTONE") ||
		(ack.access == "ALLOW" && !allows(ent, e.Now)) {
		return nil, ErrConflict
	}
	if d == nil {
		return nil, nil
	}
	return &feed.AcceptedAck{
		Scope: p.Scope, Fence: f, ConfigRef: issued.ConfigRef,
		RuntimeDigest: outcome.RuntimeDigest, VerifiedAt: outcome.VerifiedAt.UTC(),
	}, nil
}

func (a Assignment) assignedReal() bool {
	return a.Role == "REAL" && a.Status == "ASSIGNED" && id(a.NodeID) && id(a.ChainID) && id(a.AssignmentID) &&
		id(a.AgentIncarnation) && decimal(a.AssignmentGeneration)
}

func profileRole(role string) bool { return role == "DEFAULT" || role == "ROUTE" }

func allows(e feed.Entitlement, now time.Time) bool {
	return e.Enabled && len(e.DisableReasons) == 0 && e.PendingDurationMs == "" &&
		(e.QuotaBytes == "" || (e.QuotaBytes != "0" && decimal(e.QuotaBytes))) &&
		(e.ExpiresAt == nil || now.Before(*e.ExpiresAt))
}
