package topology

import "slices"

type Status string

const (
	Pending     Status = "PENDING"
	Running     Status = "RUNNING"
	Paused      Status = "PAUSED"
	Quarantined Status = "QUARANTINED"
	Succeeded   Status = "SUCCEEDED"
)

// Action is internal planner vocabulary, not a CT endpoint or wire step schema.
type Action string

const (
	ReserveTarget Action = "reserve"
	StageTarget   Action = "stage"
	ReplaceSource Action = "replace"
	StopSource    Action = "stop"
	FenceSource   Action = "fence"
	ApplyTarget   Action = "apply"
	VerifyTarget  Action = "verify"
	CommitMove    Action = "commit"
	PauseMove     Action = "pause"
	RetryMove     Action = "retry"
)

// MoveGuard comes from the current authorized catalog view. The catalog owns
// locking, scoped CAS, allocation of the next operation revision, and persistence.
// SourceFence attests under this current guard that the old runtime is still
// stopped through revocation and restart blocking, not merely absent from CH
// or membership. It is required at SOURCE_FENCED and rechecked afterwards.
type MoveGuard struct {
	Authorized                                                   bool
	State                                                        SnapshotState
	OperationID, ExpectedRevision, CurrentRevision, NextRevision string
	Fence                                                        MoveFence
	SourceFence                                                  StepScope
}

// StepScope binds an observation to an operation and issued assignment fence.
type StepScope struct {
	OperationID      string
	Binding          Binding
	TopologyRevision string
}

// RuntimeFence is the internal comparison key of an accepted CT apply ACK and
// its independently captured probe. Adapters resolve node/chain/assignment,
// both ACK generations, and incarnation against authenticated context first.
type RuntimeFence struct {
	Scope                              StepScope
	AgentIncarnation, DocumentRevision string
	Activation                         Activation
}

// RuntimeEvidence keeps trusted current issuance, accepted local apply evidence,
// and independent probe identity separate. An empty value is missing evidence.
type RuntimeEvidence struct {
	Current, Applied, Probed RuntimeFence
}

// Credential is metadata about a trusted reservation, never credential bytes.
type Credential struct {
	Ref string
	Binding
}

// Reservation includes the moving node's high-water mark before this issuance.
// The catalog must supply the complete scoped history; the planner cannot issue,
// authenticate or verify possession of a credential.
type Reservation struct {
	Generation                                 string
	TargetAssignmentID, TargetTopologyRevision string
	Credential                                 *Credential
	HighestIssuedGeneration                    string
	PriorCredentialRefs                        []string
}

// Facts are positive attestations from the trusted owner of each boundary. No
// bit may be inferred from timeouts, membership alone, or CH telemetry.
type Facts uint16

const (
	TargetStaged Facts = 1 << iota
	TargetNoListener
	OldRuntimeStopped
	OldScopeRevoked
	OldRestartBlocked
	OldRevocationVerified
	IndependentPath
	EgressVerified
	SafeToResume
)

func (f Facts) has(required Facts) bool { return f&required == required }

// ResumeCheckpoint binds a safety observation to the action and last accepted
// milestone at capture time. Refreshing CAS does not refresh this evidence.
type ResumeCheckpoint struct {
	Action            Action
	Phase             Phase
	OperationRevision string
}

// Observation is the evidence for one requested milestone. SafeToResume means
// the pending step did not have an uncertain effect and its existing reservation
// (if any) remains usable; ResumeAt identifies the captured checkpoint.
// ReplacementSource is the verified switch's resulting chain stamp, not a new
// unverified desired or publication request.
type Observation struct {
	Scope             StepScope
	Facts             Facts
	ResumeAt          ResumeCheckpoint
	Reservation       *Reservation
	Runtime           RuntimeEvidence
	ReplacementSource ChainStamp
}

// Move is a value-only planning cursor, not a durable operation record. Callers
// must atomically recheck and persist accepted decisions before using them.
type Move struct {
	plan           MovePlan
	id, revision   string
	targetRevision string
	phase          Phase
	status         Status
	diagnostic     Code
	applied        RuntimeFence
}

// Begin binds a preview to the caller's operation identity without reserving B.
func (p MovePlan) Begin(operationID, revision string) (Move, error) {
	if p.Phase() != Plan || !uuid.MatchString(operationID) || !decimal(revision) {
		return Move{}, Conflict
	}
	return Move{plan: p, id: operationID, revision: revision, phase: Plan, status: Pending}, nil
}

func (m Move) Phase() Phase        { return m.phase }
func (m Move) Status() Status      { return m.status }
func (m Move) OperationID() string { return m.id }
func (m Move) Revision() string    { return m.revision }

// TargetTopologyRevision is B's issued move intent, not its request CAS.
func (m Move) TargetTopologyRevision() string { return m.targetRevision }
func (m Move) Fence() MoveFence               { return m.plan.fence }
func (m Move) Diagnostic() Code               { return m.diagnostic }

// Target is the planned assignment after reservation, never evidence of
// effectiveness. Even after COMMITTED this move only proposes STANDBY.
func (m Move) Target() Assignment {
	if m.plan.fence.Reserved == (Binding{}) {
		return Assignment{}
	}
	return Assignment{Binding: m.plan.fence.Reserved, Role: Edge, Activation: Standby, NextHop: m.plan.targetNextHop}
}

// NextAction reports the next guard to satisfy, not a command to execute.
func (m Move) NextAction() Action {
	switch m.status {
	case Paused:
		return RetryMove
	case Pending, Running:
		// Check the milestone below.
	default:
		return ""
	}
	switch m.phase {
	case Plan:
		return ReserveTarget
	case Reserved:
		return StageTarget
	case Staged:
		if m.plan.fence.Replacement != (Binding{}) {
			return ReplaceSource
		}
		return StopSource
	case SourceReplaced:
		return StopSource
	case SourceStopped:
		return FenceSource
	case SourceFenced:
		return ApplyTarget
	case TargetApplied:
		return VerifyTarget
	case TargetVerified:
		return CommitMove
	default:
		return ""
	}
}

// Advance returns the original cursor on rejection. Missing safety proof at a
// valid stop/fence/apply/verify attempt is a quarantine decision (same milestone,
// diagnostic set), not an error returned alongside a partially accepted step.
func (m Move) Advance(action Action, guard MoveGuard, o Observation) (Move, error) {
	if err := checkSnapshot(guard.Authorized, guard.State); err != nil {
		return m, err
	}
	if m.id == "" {
		return m, Conflict
	}
	if guard.OperationID != m.id || guard.ExpectedRevision != m.revision || guard.CurrentRevision != m.revision || guard.Fence != m.Fence() ||
		!decimal(guard.NextRevision) || compareDecimal(guard.NextRevision, m.revision) <= 0 {
		return m, StaleRevision
	}
	want := m.NextAction()
	if want == "" || action != want && !(action == PauseMove && want != RetryMove) {
		return m, Conflict
	}
	scope := m.scope(action, o.ReplacementSource.Effective)
	if o.Scope != scope {
		return m, StaleRevision
	}
	if action == PauseMove || action == RetryMove {
		if !o.Facts.has(SafeToResume) {
			return m, Conflict
		}
		if o.ResumeAt != (ResumeCheckpoint{Action: action, Phase: m.phase, OperationRevision: m.revision}) {
			return m, StaleRevision
		}
	}
	next := m
	next.revision, next.status = guard.NextRevision, Running
	quarantine := func(code Code) (Move, error) {
		next.status, next.diagnostic = Quarantined, code
		return next, nil
	}
	if action == FenceSource || m.phase == SourceFenced || m.phase == TargetApplied || m.phase == TargetVerified {
		if guard.SourceFence == (StepScope{}) {
			return quarantine(UntrustedSnapshot)
		}
		if guard.SourceFence != m.scope(FenceSource, "") {
			return m, StaleRevision
		}
	}
	switch action {
	case ReserveTarget:
		b, err := reserve(m.Fence(), o.Reservation)
		if err != nil {
			return m, err
		}
		next.plan.fence.Reserved, next.phase = b, Reserved
		next.targetRevision = o.Reservation.TargetTopologyRevision
	case StageTarget:
		if !o.Facts.has(TargetStaged | TargetNoListener) {
			return m, Conflict
		}
		next.phase = Staged
	case ReplaceSource:
		after, before := o.ReplacementSource, m.Fence().Source
		if !after.valid() || after.ChainID != before.ChainID ||
			compareDecimal(after.Desired, before.Desired) < 0 || compareDecimal(after.Effective, before.Effective) <= 0 {
			return m, StaleRevision
		}
		if (before.Published == "" && after.Published != "") ||
			(before.Published != "" && (after.Published != after.Effective || compareDecimal(after.Published, before.Published) <= 0)) {
			return m, Conflict
		}
		if err := appliedFor(o.Runtime, scope, Active); err != nil {
			return m, err
		}
		if o.Runtime.Probed == (RuntimeFence{}) || !o.Facts.has(IndependentPath) {
			return m, Conflict
		}
		if o.Runtime.Probed != o.Runtime.Applied {
			return m, StaleRevision
		}
		next.plan.fence.Source, next.phase = after, SourceReplaced
	case StopSource:
		if !o.Facts.has(OldRuntimeStopped) {
			return quarantine(UntrustedSnapshot)
		}
		next.phase = SourceStopped
	case FenceSource:
		if !o.Facts.has(OldScopeRevoked | OldRestartBlocked | OldRevocationVerified) {
			return quarantine(UntrustedSnapshot)
		}
		next.phase = SourceFenced
	case ApplyTarget:
		if o.Runtime.Applied == (RuntimeFence{}) {
			return quarantine(Unavailable)
		}
		if o.Runtime.Current == (RuntimeFence{}) {
			return quarantine(UntrustedSnapshot)
		}
		if err := appliedFor(o.Runtime, scope, Standby); err != nil {
			return m, err
		}
		next.applied, next.phase = o.Runtime.Applied, TargetApplied
	case VerifyTarget:
		if o.Runtime.Current == (RuntimeFence{}) {
			return quarantine(UntrustedSnapshot)
		}
		if o.Runtime.Current != m.applied || o.Runtime.Probed != (RuntimeFence{}) && o.Runtime.Probed != m.applied {
			return m, StaleRevision
		}
		if o.Runtime.Probed == (RuntimeFence{}) || !o.Facts.has(IndependentPath|EgressVerified) {
			return quarantine(UntrustedSnapshot)
		}
		next.phase = TargetVerified
	case CommitMove:
		if o.Runtime.Current == (RuntimeFence{}) {
			return quarantine(UntrustedSnapshot)
		}
		if o.Runtime.Current != m.applied {
			return m, StaleRevision
		}
		next.phase, next.status = Committed, Succeeded
	case PauseMove:
		next.status = Paused
	}
	return next, nil
}

func (m Move) scope(action Action, replacementRevision string) StepScope {
	f := m.Fence()
	switch action {
	case StageTarget, ApplyTarget, VerifyTarget, CommitMove:
		return StepScope{m.id, f.Reserved, m.targetRevision}
	case ReplaceSource:
		return StepScope{m.id, f.Replacement, replacementRevision}
	default:
		return StepScope{m.id, f.Old, f.Source.Effective}
	}
}

func reserve(f MoveFence, r *Reservation) (Binding, error) {
	if r == nil || r.Credential == nil || r.Credential.Ref == "" ||
		!decimal(r.HighestIssuedGeneration) || !decimal(r.Generation) ||
		!decimal(r.TargetTopologyRevision) || compareDecimal(r.TargetTopologyRevision, f.Target.Desired) < 0 ||
		compareDecimal(r.TargetTopologyRevision, f.Target.Effective) <= 0 ||
		compareDecimal(r.HighestIssuedGeneration, f.Old.Generation) < 0 ||
		compareDecimal(r.Generation, r.HighestIssuedGeneration) <= 0 ||
		slices.Contains(r.PriorCredentialRefs, r.Credential.Ref) {
		return Binding{}, Conflict
	}
	b := r.Credential.Binding
	if !b.valid() || b.NodeID != f.Old.NodeID || b.ChainID != f.Target.ChainID || b.Generation != r.Generation ||
		b.AssignmentID != r.TargetAssignmentID || b.AssignmentID == f.Old.AssignmentID || b.AssignmentID == f.Replacement.AssignmentID {
		return Binding{}, Conflict
	}
	return b, nil
}

func appliedFor(e RuntimeEvidence, scope StepScope, activation Activation) error {
	if e.Applied == (RuntimeFence{}) || e.Current == (RuntimeFence{}) {
		return Conflict
	}
	if e.Current != e.Applied || e.Current.Scope != scope || e.Current.Activation != activation ||
		!uuid.MatchString(e.Current.AgentIncarnation) || !decimal(e.Current.DocumentRevision) {
		return StaleRevision
	}
	return nil
}
