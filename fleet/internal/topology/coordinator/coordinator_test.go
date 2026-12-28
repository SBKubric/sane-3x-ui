package coordinator_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/operations"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/topology"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/topology/coordinator"
)

func TestStartAndReserveThroughOperationCAS(t *testing.T) {
	ctx := context.Background()
	p := new(memoryPort)
	c := coordinator.New(p)
	access, request, view := fixture()
	started, err := c.Start(ctx, access, request, view)
	if err != nil {
		t.Fatal(err)
	}
	m := started.Checkpoint.Move()
	if started.Replayed || m.OperationID() != id(90) || m.Revision() != "1" || m.Phase() != topology.Plan || m.Status() != topology.Pending || m.Target() != (topology.Assignment{}) {
		t.Fatalf("bad initial move: %+v", m)
	}
	access.OperationID, access.ActorID = m.OperationID(), id(91) // separately authorized actor
	g, o := reserveInput(m)
	checkpoint, err := c.Advance(ctx, access, started.Checkpoint, topology.ReserveTarget, g, o)
	if err != nil {
		t.Fatal(err)
	}
	next := checkpoint.Move()
	if next.Revision() != "2" || next.Status() != topology.Running || next.Phase() != topology.Reserved || next.Target().Binding != o.Reservation.Credential.Binding || next.Target().Activation != topology.Standby {
		t.Fatalf("bad reserved cursor: %+v", next)
	}
	if p.actor != access.ActorID || p.scope != access.Scope || p.expected != started.Operation || p.op != (operations.Operation{ID: id(90), Revision: 2, State: operations.State{Phase: "RESERVED", Status: "RUNNING"}}) || m != started.Checkpoint.Move() {
		t.Fatalf("incorrect persistence CAS or changed input: %+v", p.op)
	}
}

func TestAmbiguousAdvanceReadbackDoesNotRecoverEvidence(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		commit      bool
		writeErr    error
		badResponse bool
	}{
		{"unavailable after commit", true, operations.ErrUnavailable, false},
		{"deadline after commit", true, context.DeadlineExceeded, false},
		{"unavailable before commit", false, operations.ErrUnavailable, false},
		{"unexpected response after commit", true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := new(memoryPort)
			c := coordinator.New(p)
			a, _, _, started := start(t, c)
			before := started.Checkpoint.Move()
			g, o := reserveInput(before)
			p.advanceFault, p.commitOnFault, p.badAdvanceResponse = tc.writeErr, tc.commit, tc.badResponse
			next, err := c.Advance(ctx, a, started.Checkpoint, topology.ReserveTarget, g, o)
			if !errors.Is(err, coordinator.ErrReconciliationRequired) || next != (coordinator.Checkpoint{}) || started.Checkpoint.Move() != before || p.advances != 1 {
				t.Fatalf("ambiguous write exposed decision or retried: %+v, %v", next.Move(), err)
			}
			foreign := a
			foreign.Scope.TargetID = id(88)
			if op, err := c.Readback(ctx, foreign, started.Checkpoint); !errors.Is(err, topology.ScopeDenied) || op != (operations.Operation{}) || p.gets != 0 {
				t.Fatalf("foreign read leaked projection: %+v, %v", op, err)
			}
			op, err := c.Readback(ctx, a, started.Checkpoint)
			want := started.Operation
			if tc.commit {
				want.Revision, want.State = 2, operations.State{Phase: "RESERVED", Status: "RUNNING"}
			}
			if err != nil || op != want || p.gets != 1 || p.advances != 1 {
				t.Fatalf("readback = %+v, %v; want %+v", op, err, want)
			}
			if tc.commit {
				p.advanceFault, p.badAdvanceResponse = nil, false
				if next, err := c.Advance(ctx, a, started.Checkpoint, topology.ReserveTarget, g, o); !errors.Is(err, operations.ErrStaleRevision) || next != (coordinator.Checkpoint{}) || p.advanceWrites != 1 {
					t.Fatalf("stale attempt adopted projection: %+v, %v", next.Move(), err)
				}
			}
		})
	}
}

func start(t *testing.T, c *coordinator.Coordinator) (coordinator.Access, coordinator.StartRequest, coordinator.StartSnapshot, coordinator.StartResult) {
	t.Helper()
	a, req, in := fixture()
	s, err := c.Start(context.Background(), a, req, in)
	if err != nil {
		t.Fatal(err)
	}
	a.OperationID = s.Operation.ID
	return a, req, in, s
}

func id(n int) string { return fmt.Sprintf("c7000000-0000-4000-8000-%012d", n) }

func fixture() (coordinator.Access, coordinator.StartRequest, coordinator.StartSnapshot) {
	const revision = "9007199254740993"
	source, target := id(1), id(2)
	var all []topology.Assignment
	inventory := make(topology.Inventory)
	chain := func(chainID string, base int, standby bool) topology.ChainSnapshot {
		real, bridge, active, spare := id(base), id(base+1), id(base+2), id(base+3)
		g := topology.Graph{RealNodeID: real, BridgeNodeIDs: []string{bridge}, ActiveEdgeNodeID: active}
		bind := func(node string, n int) topology.Binding {
			inventory[node] = true
			return topology.Binding{NodeID: node, ChainID: chainID, AssignmentID: id(n + 50), Generation: "8"}
		}
		all = append(all,
			topology.Assignment{Binding: bind(real, base), Role: topology.Real},
			topology.Assignment{Binding: bind(bridge, base+1), Role: topology.Bridge, Position: new(int), NextHop: real},
			topology.Assignment{Binding: bind(active, base+2), Role: topology.Edge, Activation: topology.Active, NextHop: bridge},
		)
		if standby {
			g.StandbyEdgeNodeIDs = []string{spare}
			all = append(all, topology.Assignment{Binding: bind(spare, base+3), Role: topology.Edge, Activation: topology.Standby, NextHop: bridge})
		}
		return topology.ChainSnapshot{Mode: topology.Managed, Stamp: topology.ChainStamp{ChainID: chainID, Desired: revision, Effective: revision}, Graph: g}
	}
	a, b := chain(source, 10, true), chain(target, 20, false)
	old, actor := all[3].Binding, id(80)
	access := coordinator.Access{Authorized: true, ActorID: actor, Scope: operations.Scope{OwnerID: actor, TargetID: old.AssignmentID, Kind: operations.EdgeMove}, SourceChainID: source, TargetChainID: target}
	request := coordinator.StartRequest{Key: id(81), IfMatch: `"assignment-a-v1-r1"`, Move: topology.MoveRequest{
		TargetChainID: target, TargetRole: topology.Edge, TargetActivation: topology.Standby, ExpectedSourceRevision: revision, ExpectedTargetRevision: revision,
	}}
	view := coordinator.StartSnapshot{AssignmentETag: request.IfMatch, Move: topology.MoveSnapshot{Authorized: true, State: topology.Trusted,
		Source: a, Target: b, ExpectedSource: old, Inventory: inventory, Effective: all,
	}}
	return access, request, view
}

func reserveInput(m topology.Move) (topology.MoveGuard, topology.Observation) {
	f := m.Fence()
	b := topology.Binding{NodeID: f.Old.NodeID, ChainID: f.Target.ChainID, AssignmentID: id(82), Generation: "9"}
	g := topology.MoveGuard{Authorized: true, State: topology.Trusted, OperationID: m.OperationID(), ExpectedRevision: "1", CurrentRevision: "1", NextRevision: "2", Fence: f}
	o := topology.Observation{Scope: topology.StepScope{OperationID: m.OperationID(), Binding: f.Old, TopologyRevision: f.Source.Effective}, Reservation: &topology.Reservation{
		Generation: b.Generation, TargetAssignmentID: b.AssignmentID, TargetTopologyRevision: "9007199254740994", HighestIssuedGeneration: f.Old.Generation,
		Credential: &topology.Credential{Ref: "issued-ref", Binding: b},
	}}
	return g, o
}

// memoryPort models E02's atomic scoped CAS and key contract; the planner is real.
// This fake holds one operation by design.
type memoryPort struct {
	mu                                sync.Mutex
	scope                             operations.Scope
	key, actor                        string
	hash                              operations.RequestHash
	op, expected                      operations.Operation
	starts, advances, gets            int
	startWrites, advanceWrites        int
	loseStartResponse                 bool
	advanceFault                      error
	commitOnFault, badAdvanceResponse bool
	entered                           chan<- struct{}
	release                           <-chan struct{}
}

func (p *memoryPort) Start(_ context.Context, scope operations.Scope, key string, hash operations.RequestHash) (operations.Operation, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts++
	if p.op.ID != "" {
		if p.scope != scope || p.key != key || p.hash != hash {
			return operations.Operation{}, false, operations.ErrIdempotencyConflict
		}
		return p.op, true, nil
	}
	p.scope, p.key, p.hash = scope, key, hash
	p.op = operations.Operation{ID: id(90), Revision: 1, State: operations.State{Phase: "PLAN", Status: "PENDING"}}
	p.startWrites++
	if p.loseStartResponse {
		return operations.Operation{}, false, context.DeadlineExceeded
	}
	return p.op, false, nil
}

func (p *memoryPort) Advance(_ context.Context, scope operations.Scope, actor string, expected operations.Operation, next operations.State) (operations.Operation, error) {
	if p.entered != nil {
		p.entered <- struct{}{}
		<-p.release
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.advances++
	if p.scope != scope || p.op != expected {
		return operations.Operation{}, operations.ErrStaleRevision
	}
	if p.advanceFault != nil && !p.commitOnFault {
		return operations.Operation{}, p.advanceFault
	}
	p.actor, p.expected = actor, expected
	p.op.Revision++
	p.op.State = next
	p.advanceWrites++
	if p.badAdvanceResponse {
		wrong := p.op
		wrong.ID = id(99)
		return wrong, nil
	}
	if p.advanceFault != nil {
		return operations.Operation{}, p.advanceFault
	}
	return p.op, nil
}

func (p *memoryPort) Get(_ context.Context, scope operations.Scope, opID string) (operations.Operation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gets++
	if p.scope != scope || p.op.ID != opID {
		return operations.Operation{}, operations.ErrNotFound
	}
	return p.op, nil
}
