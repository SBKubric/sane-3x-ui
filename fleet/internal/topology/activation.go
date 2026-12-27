package topology

// ActivationSnapshot comes from a fresh read of B after the standby commit.
// Issued is the current trusted identity of the verified standby document.
type ActivationSnapshot struct {
	Chain      ChainSnapshot
	Expected   ChainStamp
	State      SnapshotState
	Authorized bool
	Inventory  Inventory
	Effective  []Assignment
	Issued     RuntimeFence
}

// ActivationPlan proposes one atomic switch. It does not publish or apply a
// route; the old active edge must not be dropped or promoted independently.
type ActivationPlan struct {
	Expected        ChainStamp
	Promote, Demote Binding
	Verified        RuntimeFence
}

// PlanActivation is explicit and separate from moving. It requires the exact
// verified standby still effective in B and preserves one active edge via a
// paired promotion and demotion. It does not activate or publish either edge.
func (m Move) PlanActivation(in ActivationSnapshot) (ActivationPlan, error) {
	if err := checkSnapshot(in.Authorized, in.State); err != nil {
		return ActivationPlan{}, err
	}
	if m.phase != Committed || m.status != Succeeded {
		return ActivationPlan{}, Conflict
	}
	b, target := in.Chain, m.Target()
	if b.Mode != Managed || !b.Stamp.valid() || b.Stamp.ChainID != target.ChainID {
		return ActivationPlan{}, InvalidGraph
	}
	if b.Stamp != in.Expected || in.Issued != m.applied ||
		b.Stamp.Desired != m.targetRevision || b.Stamp.Effective != m.targetRevision {
		return ActivationPlan{}, StaleRevision
	}
	if _, err := ValidateEffective(b.Stamp.ChainID, b.Graph, in.Inventory, in.Effective); err != nil {
		return ActivationPlan{}, err
	}
	standby := findAssignment(in.Effective, b.Stamp.ChainID, target.NodeID)
	if standby != target {
		return ActivationPlan{}, StaleRevision
	}
	incumbent := findAssignment(in.Effective, b.Stamp.ChainID, b.Graph.ActiveEdgeNodeID)
	return ActivationPlan{Expected: b.Stamp, Promote: target.Binding, Demote: incumbent.Binding, Verified: m.applied}, nil
}
