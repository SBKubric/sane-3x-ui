package topology

import "fmt"

// SnapshotState describes the catalog/evidence view, not CH route health.
type SnapshotState uint8

const (
	Missing SnapshotState = iota
	Untrusted
	Trusted
)

func checkSnapshot(authorized bool, state SnapshotState) error {
	if !authorized {
		return ScopeDenied
	}
	switch state {
	case Trusted:
		return nil
	case Missing:
		return Unavailable
	default:
		return UntrustedSnapshot
	}
}

// ChainStamp scopes the CT counters to one chain. Empty Published means not
// published. A move requires an effective topology, separate from desired.
type ChainStamp struct {
	ChainID, Desired, Effective, Published string
}

func (s ChainStamp) valid() bool {
	return uuid.MatchString(s.ChainID) && decimal(s.Desired) && decimal(s.Effective) &&
		(s.Published == "" || decimal(s.Published))
}

type ChainSnapshot struct {
	Mode  Mode
	Stamp ChainStamp
	Graph Graph // the effective graph, not pending desired intent
}

// MoveRequest is the planning input corresponding to CT MoveRequest. The
// transport is responsible for closed decoding, header validation and replay.
type MoveRequest struct {
	TargetChainID, SourceReplacementNodeID         string
	TargetRole                                     Role
	TargetActivation                               Activation
	ExpectedSourceRevision, ExpectedTargetRevision string
}

// MoveSnapshot is a scoped, caller-owned view. ExpectedSource is the assignment
// binding resolved from the existing-resource precondition, not a local hop ID.
// The owner must enforce the full assignment CAS (including its revision).
type MoveSnapshot struct {
	Source, Target ChainSnapshot
	ExpectedSource Binding
	Inventory      Inventory
	Effective      []Assignment
	State          SnapshotState
	Authorized     bool
}

// MoveFence is the pair of scoped chain stamps and the relevant assignment
// bindings. Source remains the old binding after revocation, not a grant of access.
type MoveFence struct {
	Source, Target             ChainStamp
	Old, Replacement, Reserved Binding
}

// MovePlan is an immutable preview; it reserves nothing and has no operation ID.
type MovePlan struct {
	fence         MoveFence
	targetNextHop string
}

func (p MovePlan) Phase() Phase {
	if p.targetNextHop == "" {
		return ""
	}
	return Plan
}
func (p MovePlan) Replacement() Binding  { return p.fence.Replacement }
func (p MovePlan) TargetNextHop() string { return p.targetNextHop }

// PreviewMove validates an edge-to-standby move against both effective topology
// views. It requires a named standby in A when the moving edge is active in A.
func PreviewMove(req MoveRequest, in MoveSnapshot) (MovePlan, error) {
	if err := checkSnapshot(in.Authorized, in.State); err != nil {
		return MovePlan{}, err
	}
	a, b := in.Source, in.Target
	if !a.Stamp.valid() || !b.Stamp.valid() || a.Mode != Managed || b.Mode != Managed ||
		!in.ExpectedSource.valid() || in.ExpectedSource.ChainID != a.Stamp.ChainID ||
		!uuid.MatchString(req.TargetChainID) || req.TargetChainID == a.Stamp.ChainID ||
		req.TargetChainID != b.Stamp.ChainID || req.TargetRole != Edge || req.TargetActivation != Standby {
		return MovePlan{}, InvalidGraph
	}
	if req.ExpectedSourceRevision != a.Stamp.Desired || req.ExpectedTargetRevision != b.Stamp.Desired {
		return MovePlan{}, StaleRevision
	}
	if _, err := ValidateEffective(a.Stamp.ChainID, a.Graph, in.Inventory, in.Effective); err != nil {
		return MovePlan{}, err
	}
	if _, err := ValidateEffective(b.Stamp.ChainID, b.Graph, in.Inventory, in.Effective); err != nil {
		return MovePlan{}, err
	}
	moving := findAssignment(in.Effective, a.Stamp.ChainID, in.ExpectedSource.NodeID)
	if moving.Binding != in.ExpectedSource {
		return MovePlan{}, StaleRevision
	}
	if moving.Role != Edge {
		return MovePlan{}, InvalidGraph
	}
	var replacement Binding
	if moving.Activation == Active {
		r := findAssignment(in.Effective, a.Stamp.ChainID, req.SourceReplacementNodeID)
		if r.Role != Edge || r.Activation != Standby {
			return MovePlan{}, fmt.Errorf("%w: active source requires a different same-chain standby", Conflict)
		}
		replacement = r.Binding
	} else if req.SourceReplacementNodeID != "" {
		return MovePlan{}, fmt.Errorf("%w: standby source does not switch the active edge", Conflict)
	}
	return MovePlan{MoveFence{Source: a.Stamp, Target: b.Stamp, Old: moving.Binding, Replacement: replacement}, b.Graph.BridgeNodeIDs[0]}, nil
}

func findAssignment(effective []Assignment, chainID, nodeID string) Assignment {
	for _, a := range effective {
		if a.ChainID == chainID && a.NodeID == nodeID {
			return a
		}
	}
	return Assignment{}
}

type Phase string

const (
	Plan           Phase = "PLAN"
	Reserved       Phase = "RESERVED"
	Staged         Phase = "STAGED"
	SourceReplaced Phase = "SOURCE_REPLACED"
	SourceStopped  Phase = "SOURCE_STOPPED"
	SourceFenced   Phase = "SOURCE_FENCED"
	TargetApplied  Phase = "TARGET_APPLIED"
	TargetVerified Phase = "TARGET_VERIFIED"
	Committed      Phase = "COMMITTED"
)
