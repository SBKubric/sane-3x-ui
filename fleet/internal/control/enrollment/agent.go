package enrollment

import (
	"context"
	"errors"
	"regexp"
	"slices"
)

var (
	ErrInvalidSyntax       = errors.New("INVALID_SYNTAX")
	ErrUnsupportedProtocol = errors.New("UNSUPPORTED_PROTOCOL")
)

type AgentAction string

// These are C0 policy names, not routes or capability tokens.
const (
	ReportNeutralCapability AgentAction = "reportNeutralCapability"
	OwnAssignment           AgentAction = "ownAssignment"
	RealBusiness            AgentAction = "realBusiness"
)

// AgentTarget is independently resolved for the operation. For a neutral
// report both assignment fields are absent.
type AgentTarget struct {
	NodeID, ChainID, AssignmentID string
}

// PeerEvidence is resolved per call by the mTLS adapter. Validating the
// transport alone is not enough; Agent also checks the binding in the store.
type PeerEvidence struct {
	VerifiedMTLS          bool
	Identity              Identity
	ChainID, AssignmentID string
}

// CapabilityOffer and CapabilitySelection are internal values using CT terms.
// Transport adapters own decoding/encoding the existing CT/CH DTOs.
type CapabilityOffer struct {
	ProtocolVersions, Capabilities, Protocols []string
}

type CapabilitySelection struct {
	ProtocolVersion         string
	Capabilities, Protocols []string
}

// Agent handles only neutral capability reports. Any other action (including
// assigned desired/ACK and real business actions) is denied by this module. The
// result contains no endpoint, assignment data, or transferable authority.
func (s *Service) Agent(ctx context.Context, action AgentAction, target AgentTarget, peer PeerEvidence, offer CapabilityOffer) (CapabilitySelection, error) {
	if !peer.VerifiedMTLS || !peer.Identity.valid() {
		return CapabilitySelection{}, ErrUnauthenticated
	}
	if action != ReportNeutralCapability || target.NodeID != peer.Identity.NodeID ||
		target.ChainID != "" || peer.ChainID != "" || target.AssignmentID != "" || peer.AssignmentID != "" {
		return CapabilitySelection{}, ErrScopeDenied
	}

	var selected CapabilitySelection
	err := s.transact(ctx, func(tx Tx) error {
		n, found, err := tx.Node(target.NodeID)
		if err != nil {
			return ErrUnavailable
		}
		if !found || !n.Active || n.NodeID != target.NodeID || n.Current.NodeID != target.NodeID ||
			!n.Current.valid() || n.Current.Fingerprint != peer.Identity.Fingerprint {
			return ErrUnauthenticated
		}
		if n.Status != PendingApproval && n.Status != Unassigned {
			return ErrScopeDenied
		}
		if n.Current != peer.Identity {
			return ErrStaleRevision
		}
		selected, err = selectNeutral(offer)
		return err
	})
	if err != nil {
		return CapabilitySelection{}, err
	}
	return selected, nil
}

var capability = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)*$`)

func selectNeutral(offer CapabilityOffer) (CapabilitySelection, error) {
	protocols := [...]string{"VLESS", "AWG", "WG"}
	capabilities := [...]string{"ROLE_REAL", "ROLE_BRIDGE", "ROLE_EDGE", "SCOPED_DESIRED", "APPLIED_ACK", "GENERATION_FENCE"}

	if len(offer.ProtocolVersions) == 0 ||
		!validSet(offer.ProtocolVersions, func(v string) bool { return v != "0" && decimal.MatchString(v) }) ||
		!validSet(offer.Capabilities, capability.MatchString) ||
		!validSet(offer.Protocols, func(p string) bool { return slices.Contains(protocols[:], p) }) {
		return CapabilitySelection{}, ErrInvalidSyntax
	}
	if !slices.Contains(offer.ProtocolVersions, "1") {
		return CapabilitySelection{}, ErrUnsupportedProtocol
	}
	// Do not echo arbitrary offer text or select PROFILE_DESCRIPTOR_V1. A
	// ROLE_* token reports support but does not confer any topology authority.
	return CapabilitySelection{
		ProtocolVersion: "1",
		Capabilities:    intersection(capabilities[:], offer.Capabilities),
		Protocols:       intersection(protocols[:], offer.Protocols),
	}, nil
}

func validSet(values []string, valid func(string) bool) bool {
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if _, duplicate := seen[v]; duplicate || !valid(v) {
			return false
		}
		seen[v] = struct{}{}
	}
	return true
}

func intersection(known, offered []string) []string {
	selected := []string{}
	for _, v := range known {
		if slices.Contains(offered, v) {
			selected = append(selected, v)
		}
	}
	return selected
}
