package enrollment

import (
	"context"
	"math"
)

// ApprovalAuthority is resolved for this mutation by the central session/RBAC
// and CSRF adapter. AllowedNodeID is an explicit grant to approve this node,
// not the request's target copied into a trusted field.
type ApprovalAuthority struct {
	Authenticated, CSRFValid bool
	Role, AllowedNodeID      string
}

// ApprovalGuard names the exact pending binding that the operator reviewed.
// Revision is local CAS; a transport adapter must bind its own strong If-Match.
type ApprovalGuard struct {
	Identity Identity
	Revision uint64
}

func (s *Service) Approve(ctx context.Context, nodeID string, expected ApprovalGuard, authority ApprovalAuthority) (State, error) {
	if !authority.Authenticated {
		return State{}, ErrUnauthenticated
	}
	if authority.Role != "operator" || !authority.CSRFValid || authority.AllowedNodeID != nodeID ||
		expected.Identity.NodeID != nodeID || !uuid.MatchString(nodeID) {
		return State{}, ErrScopeDenied
	}

	var state State
	err := s.transact(ctx, func(tx Tx) error {
		n, found, err := tx.Node(nodeID)
		if err != nil {
			return ErrUnavailable
		}
		if !found || n.NodeID != nodeID {
			return ErrScopeDenied
		}
		if !n.Active || n.Enrolled != n.Current || n.Enrolled.NodeID != nodeID || !n.Enrolled.valid() {
			return ErrConflict
		}
		if n.Enrolled != expected.Identity || n.Revision == 0 || n.Revision != expected.Revision {
			return ErrStaleRevision
		}
		if n.Status != PendingApproval || n.Revision == math.MaxUint64 {
			return ErrConflict
		}
		n.Status = Unassigned
		n.Revision++
		if err := tx.PutNode(n); err != nil {
			return ErrUnavailable
		}
		state = n.State
		return nil
	})
	if err != nil {
		return State{}, err
	}
	return state, nil
}
