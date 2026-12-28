// Package coordinator connects the value-only edge move planner to the E02
// operation log. It does not execute commands or change the topology catalog.
package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/operations"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/topology"
)

// Persistence is the scoped E02 operation log, not a catalog or evidence store.
type Persistence interface {
	Start(context.Context, operations.Scope, string, operations.RequestHash) (operations.Operation, bool, error)
	Advance(context.Context, operations.Scope, string, operations.Operation, operations.State) (operations.Operation, error)
	Get(context.Context, operations.Scope, string) (operations.Operation, error)
}

var _ Persistence = (*operations.Store)(nil)

// Access is fresh trusted server authorization for the exact call, not client
// input. Scope.TargetID is the source assignment. At Start the actor is the
// owner and OperationID is empty; subsequent access includes E02's issued ID
// and may authorize a different actor. Both chains must be authorized.
type Access struct {
	Authorized                                         bool
	Scope                                              operations.Scope
	ActorID, SourceChainID, TargetChainID, OperationID string
}

type StartRequest struct {
	Key, IfMatch string // decoded C0 Idempotency-Key and assignment If-Match
	Move         topology.MoveRequest
}

// StartSnapshot is a current trusted catalog view. AssignmentETag must be the
// resource/version-bound validator for Move.ExpectedSource (not a chain ETag).
type StartSnapshot struct {
	AssignmentETag string
	Move           topology.MoveSnapshot
}

// Checkpoint is an in-process planning cursor, never a durable evidence record
// or execution permit. Only this adapter can produce one from a successful write
// or a fingerprint-verified replay of the initial state.
type Checkpoint struct {
	scope operations.Scope
	move  topology.Move
}

// Move returns a copy for inspecting the planner's decision, not a command.
func (p Checkpoint) Move() topology.Move { return p.move }

type StartResult struct {
	Operation  operations.Operation
	Replayed   bool
	Checkpoint Checkpoint // zero for projection-only replay after PLAN/PENDING
}

type Coordinator struct{ store Persistence }

func New(store Persistence) *Coordinator { return &Coordinator{store: store} }

// ErrReconciliationRequired means no checkpoint may be adopted from this
// outcome. An operation write may have committed; do not blindly retry it.
var ErrReconciliationRequired = errors.New("operation outcome requires reconciliation")

func (c *Coordinator) Start(ctx context.Context, access Access, req StartRequest, snapshot StartSnapshot) (StartResult, error) {
	in := snapshot.Move
	if !access.valid() || !in.Authorized || access.ActorID != access.Scope.OwnerID || access.OperationID != "" ||
		access.Scope.TargetID != in.ExpectedSource.AssignmentID || access.SourceChainID != in.ExpectedSource.ChainID ||
		access.SourceChainID != in.Source.Stamp.ChainID || access.TargetChainID != req.Move.TargetChainID ||
		access.TargetChainID != in.Target.Stamp.ChainID {
		return StartResult{}, topology.ScopeDenied
	}
	if !uuid.MatchString(req.Key) || !strongTag.MatchString(req.IfMatch) || nakedTag.MatchString(req.IfMatch) {
		return StartResult{}, operations.ErrInvalid
	}
	if req.IfMatch != snapshot.AssignmentETag {
		return StartResult{}, topology.StaleRevision
	}
	plan, err := topology.PreviewMove(req.Move, in)
	if err != nil {
		return StartResult{}, err
	}
	hash, err := fingerprint(access.Scope, req, in, plan)
	if err != nil {
		return StartResult{}, err
	}
	op, replayed, err := c.store.Start(ctx, access.Scope, req.Key, hash)
	if err != nil {
		return StartResult{}, writeError(err, operations.ErrIdempotencyConflict)
	}
	if !uuid.MatchString(op.ID) || op.Revision < 1 {
		return StartResult{}, ErrReconciliationRequired
	}
	if replayed && op.Revision > 1 {
		// E02 can return the current projection, but the phase is not a
		// reservation, matching runtime ACK, probe or recoverable cursor.
		return StartResult{Operation: op, Replayed: true}, nil
	}
	if op.Revision != 1 || op.State != state(topology.Plan, topology.Pending) {
		return StartResult{}, ErrReconciliationRequired
	}
	move, err := plan.Begin(op.ID, strconv.FormatInt(op.Revision, 10))
	if err != nil {
		return StartResult{}, ErrReconciliationRequired
	}
	return StartResult{Operation: op, Replayed: replayed, Checkpoint: Checkpoint{scope: access.Scope, move: move}}, nil
}

// Advance considers one trusted observation. The planner is pure; expose its
// new cursor only when E02 acknowledges the exact expected state and revision.
func (c *Coordinator) Advance(ctx context.Context, access Access, checkpoint Checkpoint, action topology.Action, guard topology.MoveGuard, observation topology.Observation) (Checkpoint, error) {
	if !checkpoint.permits(access) || !guard.Authorized {
		return Checkpoint{}, topology.ScopeDenied
	}
	m := checkpoint.move
	revision, ok := operationRevision(m.Revision())
	if !ok || revision == math.MaxInt64 {
		return Checkpoint{}, operations.ErrInvalid
	}
	if guard.NextRevision != strconv.FormatInt(revision+1, 10) {
		return Checkpoint{}, topology.StaleRevision
	}
	next, err := m.Advance(action, guard, observation)
	if err != nil {
		return Checkpoint{}, err
	}
	expected := operations.Operation{ID: m.OperationID(), Revision: revision, State: state(m.Phase(), m.Status())}
	nextState := state(next.Phase(), next.Status())
	op, err := c.store.Advance(ctx, access.Scope, access.ActorID, expected, nextState)
	if err != nil {
		return Checkpoint{}, writeError(err, operations.ErrStaleRevision)
	}
	if op != (operations.Operation{ID: expected.ID, Revision: revision + 1, State: nextState}) {
		return Checkpoint{}, ErrReconciliationRequired
	}
	return Checkpoint{scope: checkpoint.scope, move: next}, nil
}

// Readback inspects the scoped row, for example after an ambiguous Advance.
// Even an exact match to the intended next projection cannot prove which actor
// or observation won the CAS. It never issues a new checkpoint or retries.
func (c *Coordinator) Readback(ctx context.Context, access Access, checkpoint Checkpoint) (operations.Operation, error) {
	if !checkpoint.permits(access) {
		return operations.Operation{}, topology.ScopeDenied
	}
	m := checkpoint.move
	revision, ok := operationRevision(m.Revision())
	if !ok {
		return operations.Operation{}, operations.ErrInvalid
	}
	op, err := c.store.Get(ctx, access.Scope, access.OperationID)
	if err != nil {
		return operations.Operation{}, err
	}
	if op.ID != access.OperationID || op.Revision < revision ||
		op.Revision == revision && op.State != state(m.Phase(), m.Status()) {
		return operations.Operation{}, ErrReconciliationRequired
	}
	return op, nil
}

func (a Access) valid() bool {
	return a.Authorized && a.Scope.Kind == operations.EdgeMove && uuid.MatchString(a.Scope.OwnerID) &&
		uuid.MatchString(a.Scope.TargetID) && uuid.MatchString(a.ActorID) &&
		uuid.MatchString(a.SourceChainID) && uuid.MatchString(a.TargetChainID)
}

func (p Checkpoint) permits(a Access) bool {
	f := p.move.Fence()
	return a.valid() && p.scope == a.Scope && uuid.MatchString(a.OperationID) && p.move.OperationID() == a.OperationID &&
		f.Old.AssignmentID == a.Scope.TargetID && f.Source.ChainID == a.SourceChainID && f.Target.ChainID == a.TargetChainID
}

var (
	uuid      = regexp.MustCompile(`\A[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\z`)
	strongTag = regexp.MustCompile(`\A"[!#-~]+"\z`)
	nakedTag  = regexp.MustCompile(`\A"[0-9]+"\z`)
)

func operationRevision(revision string) (int64, bool) {
	r, err := strconv.ParseInt(revision, 10, 64)
	return r, err == nil && r > 0 && strconv.FormatInt(r, 10) == revision
}

func state(phase topology.Phase, status topology.Status) operations.State {
	return operations.State{Phase: string(phase), Status: string(status)}
}

// This fixed-order v1 preimage has only validated ASCII strings and fixed
// structs (no maps, bodies, credentials or runtime evidence). The key indexes
// the request in E02, and is not part of its semantic fingerprint.
func fingerprint(scope operations.Scope, req StartRequest, in topology.MoveSnapshot, plan topology.MovePlan) (operations.RequestHash, error) {
	b, err := json.Marshal(struct {
		Version, IfMatch string
		Scope            operations.Scope
		Request          topology.MoveRequest
		Source, Target   topology.ChainStamp
		Old, Replacement topology.Binding
		TargetNextHop    string
	}{"1", req.IfMatch, scope, req.Move, in.Source.Stamp, in.Target.Stamp, in.ExpectedSource, plan.Replacement(), plan.TargetNextHop()})
	if err != nil {
		return operations.RequestHash{}, operations.ErrInvalid
	}
	return operations.Fingerprint(b), nil
}

func writeError(err, rejection error) error {
	switch {
	case errors.Is(err, operations.ErrInvalid):
		return operations.ErrInvalid
	case errors.Is(err, rejection):
		return rejection
	default:
		// Transport errors (including cancellation) cannot establish rollback.
		return ErrReconciliationRequired
	}
}
