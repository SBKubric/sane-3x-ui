package coordinator_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/operations"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/topology"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/topology/coordinator"
)

func TestStartReplayBindsIntentAndFence(t *testing.T) {
	ctx := context.Background()
	p := &memoryPort{loseStartResponse: true}
	c := coordinator.New(p)
	a, r, in := fixture()
	if s, err := c.Start(ctx, a, r, in); !errors.Is(err, coordinator.ErrReconciliationRequired) || s != (coordinator.StartResult{}) || p.startWrites != 1 {
		t.Fatalf("lost Start exposed a cursor or retried: %+v, %v", s, err)
	}

	// Reauthorization and a fresh, semantically identical snapshot (different
	// assignment order) allow E02 to return PLAN without a second write.
	a, r, in = fixture()
	slices.Reverse(in.Move.Effective)
	replay, err := c.Start(ctx, a, r, in)
	if err != nil || !replay.Replayed || replay.Operation != p.op || replay.Checkpoint.Move().OperationID() != p.op.ID || p.startWrites != 1 {
		t.Fatalf("Start replay did not recover initial operation: %+v, %v", replay, err)
	}

	for _, tc := range []struct {
		name  string
		alter func(*coordinator.StartRequest, *coordinator.StartSnapshot)
	}{
		{"both preconditions valid but target intent changed", func(r *coordinator.StartRequest, s *coordinator.StartSnapshot) {
			r.Move.ExpectedTargetRevision = "9007199254740994"
			s.Move.Target.Stamp.Desired = r.Move.ExpectedTargetRevision
		}},
		{"different current assignment validator", func(r *coordinator.StartRequest, s *coordinator.StartSnapshot) {
			r.IfMatch = `"assignment-a-v1-r2"`
			s.AssignmentETag = r.IfMatch
		}},
		{"different effective source fence with same request", func(_ *coordinator.StartRequest, s *coordinator.StartSnapshot) {
			s.Move.Source.Stamp.Effective = "9007199254740992"
		}},
		{"different generation with same request", func(_ *coordinator.StartRequest, s *coordinator.StartSnapshot) {
			for i := range s.Move.Effective {
				if s.Move.Effective[i].Binding == s.Move.ExpectedSource {
					s.Move.Effective[i].Generation = "9"
				}
			}
			s.Move.ExpectedSource.Generation = "9"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, r, in := fixture()
			tc.alter(&r, &in)
			if got, err := c.Start(ctx, a, r, in); !errors.Is(err, operations.ErrIdempotencyConflict) || got != (coordinator.StartResult{}) || p.startWrites != 1 {
				t.Fatalf("conflicting reuse: %+v, %v", got, err)
			}
		})
	}
	changed := in
	changed.AssignmentETag = `"assignment-a-v1-r2"`
	calls := p.starts
	if got, err := c.Start(ctx, a, r, changed); !errors.Is(err, topology.StaleRevision) || got != (coordinator.StartResult{}) || p.starts != calls {
		t.Fatalf("old precondition reached write-capable replay: %+v, %v", got, err)
	}
}

func TestStartChecksAuthorizationAndPreconditionsBeforePersistence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*coordinator.Access, *coordinator.StartRequest, *coordinator.StartSnapshot)
		want  error
	}{
		{"unauthorized", func(a *coordinator.Access, _ *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			a.Authorized = false
		}, topology.ScopeDenied},
		{"wrong actor", func(a *coordinator.Access, _ *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			a.ActorID = id(83)
		}, topology.ScopeDenied},
		{"wrong scope assignment", func(a *coordinator.Access, _ *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			a.Scope.TargetID = id(84)
		}, topology.ScopeDenied},
		{"wrong source chain", func(a *coordinator.Access, _ *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			a.SourceChainID = id(84)
		}, topology.ScopeDenied},
		{"wrong destination chain", func(_ *coordinator.Access, r *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			r.Move.TargetChainID = id(85)
		}, topology.ScopeDenied},
		{"client operation ID", func(a *coordinator.Access, _ *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			a.OperationID = id(90)
		}, topology.ScopeDenied},
		{"weak If-Match", func(_ *coordinator.Access, r *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			r.IfMatch = `W/"weak"`
		}, operations.ErrInvalid},
		{"naked revision", func(_ *coordinator.Access, r *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			r.IfMatch = `"123"`
		}, operations.ErrInvalid},
		{"assignment CAS", func(_ *coordinator.Access, r *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			r.IfMatch = `"other-assignment-v1-r1"`
		}, topology.StaleRevision},
		{"source chain CAS", func(_ *coordinator.Access, r *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			r.Move.ExpectedSourceRevision = "9007199254740992"
		}, topology.StaleRevision},
		{"target chain CAS", func(_ *coordinator.Access, r *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			r.Move.ExpectedTargetRevision = "9007199254740992"
		}, topology.StaleRevision},
		{"untrusted view", func(_ *coordinator.Access, _ *coordinator.StartRequest, s *coordinator.StartSnapshot) {
			s.Move.State = topology.Untrusted
		}, topology.UntrustedSnapshot},
		{"real planner rejects invalid move", func(_ *coordinator.Access, r *coordinator.StartRequest, _ *coordinator.StartSnapshot) {
			r.Move.TargetActivation = topology.Active
		}, topology.InvalidGraph},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := new(memoryPort)
			c := coordinator.New(p)
			a, r, in := fixture()
			if _, err := c.Start(context.Background(), a, r, in); err != nil {
				t.Fatal(err)
			}
			tc.alter(&a, &r, &in)
			if got, err := c.Start(context.Background(), a, r, in); !errors.Is(err, tc.want) || got != (coordinator.StartResult{}) || p.starts != 1 || p.gets != 0 {
				t.Fatalf("bad guard reached even a replay lookup: %+v, %v (want %v)", got, err, tc.want)
			}
		})
	}
}

func TestAdvanceRefusesForeignCheckpointOrStaleGuard(t *testing.T) {
	type input struct {
		a coordinator.Access
		g topology.MoveGuard
		o topology.Observation
	}
	for _, tc := range []struct {
		name  string
		alter func(*input)
		want  error
	}{
		{"foreign owner", func(x *input) { x.a.Scope.OwnerID = id(85) }, topology.ScopeDenied},
		{"foreign assignment", func(x *input) { x.a.Scope.TargetID = id(85) }, topology.ScopeDenied},
		{"foreign kind", func(x *input) { x.a.Scope.Kind = operations.EdgeMoveRollback }, topology.ScopeDenied},
		{"foreign destination chain", func(x *input) { x.a.TargetChainID = id(85) }, topology.ScopeDenied},
		{"foreign operation", func(x *input) { x.a.OperationID = id(85) }, topology.ScopeDenied},
		{"malformed actor", func(x *input) { x.a.ActorID = "local-admin" }, topology.ScopeDenied},
		{"denied guard", func(x *input) { x.g.Authorized = false }, topology.ScopeDenied},
		{"missing guard snapshot", func(x *input) { x.g.State = topology.Missing }, topology.Unavailable},
		{"different guard operation", func(x *input) { x.g.OperationID = id(85) }, topology.StaleRevision},
		{"stale expected revision", func(x *input) { x.g.ExpectedRevision = "0" }, topology.StaleRevision},
		{"stale current revision", func(x *input) { x.g.CurrentRevision = "0" }, topology.StaleRevision},
		{"revision jump", func(x *input) { x.g.NextRevision = "3" }, topology.StaleRevision},
		{"noncanonical next revision", func(x *input) { x.g.NextRevision = "02" }, topology.StaleRevision},
		{"out of range next revision", func(x *input) { x.g.NextRevision = "9223372036854775808" }, topology.StaleRevision},
		{"different old generation", func(x *input) { x.g.Fence.Old.Generation = "7" }, topology.StaleRevision},
		{"different target effective stamp", func(x *input) { x.g.Fence.Target.Effective = "42" }, topology.StaleRevision},
		{"foreign observation operation", func(x *input) { x.o.Scope.OperationID = id(85) }, topology.StaleRevision},
		{"missing reservation", func(x *input) { x.o.Reservation = nil }, topology.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := new(memoryPort)
			c := coordinator.New(p)
			a, _, _, s := start(t, c)
			g, o := reserveInput(s.Checkpoint.Move())
			x := input{a, g, o}
			tc.alter(&x)
			if got, err := c.Advance(context.Background(), x.a, s.Checkpoint, topology.ReserveTarget, x.g, x.o); !errors.Is(err, tc.want) || got != (coordinator.Checkpoint{}) || p.advances != 0 || p.op != s.Operation {
				t.Fatalf("stale/foreign input reached persistence: %+v, %v (want %v)", got.Move(), err, tc.want)
			}
		})
	}
}

func TestAdvanceCASRequiresBothPriorPhaseAndStatus(t *testing.T) {
	for _, x := range []operations.State{{Phase: "RESERVED", Status: "PENDING"}, {Phase: "PLAN", Status: "PAUSED"}} {
		t.Run(x.Phase+"_"+x.Status, func(t *testing.T) {
			p := new(memoryPort)
			c := coordinator.New(p)
			a, _, _, s := start(t, c)
			p.op.State = x // persistence disagreement while keeping the revision equal
			g, o := reserveInput(s.Checkpoint.Move())
			if got, err := c.Advance(context.Background(), a, s.Checkpoint, topology.ReserveTarget, g, o); !errors.Is(err, operations.ErrStaleRevision) || got != (coordinator.Checkpoint{}) || p.advances != 1 || p.advanceWrites != 0 || p.op.State != x {
				t.Fatalf("CAS did not reject prior state mismatch: %+v, %v", got.Move(), err)
			}
		})
	}
}

func TestCompetingValidDecisionsOnlyCASWinnerGetsCheckpoint(t *testing.T) {
	entered, release := make(chan struct{}, 2), make(chan struct{})
	p := &memoryPort{entered: entered, release: release}
	c := coordinator.New(p)
	a, _, _, s := start(t, c)
	type result struct {
		next coordinator.Checkpoint
		err  error
	}
	results := make(chan result, 2)
	for i := range 2 {
		go func(a coordinator.Access, i int) {
			g, o := reserveInput(s.Checkpoint.Move())
			o.Reservation.TargetAssignmentID = id(86 + i)
			o.Reservation.Credential.AssignmentID = o.Reservation.TargetAssignmentID
			a.ActorID = id(91 + i)
			next, err := c.Advance(context.Background(), a, s.Checkpoint, topology.ReserveTarget, g, o)
			results <- result{next, err}
		}(a, i)
	}
	// Both candidates reached persistence before either can attempt the CAS.
	for range 2 {
		select {
		case <-entered:
		case r := <-results:
			close(release)
			t.Fatalf("candidate did not reach CAS: %v", r.err)
		}
	}
	close(release)
	wins := 0
	var winner coordinator.Checkpoint
	for range 2 {
		r := <-results
		if r.err == nil {
			wins++
			winner = r.next
		} else if !errors.Is(r.err, operations.ErrStaleRevision) || r.next != (coordinator.Checkpoint{}) {
			t.Fatalf("CAS loser got %+v, %v", r.next.Move(), r.err)
		}
	}
	targetByActor := map[string]string{id(91): id(86), id(92): id(87)}
	if wins != 1 || p.advances != 2 || p.advanceWrites != 1 || p.op.Revision != 2 || winner.Move().Revision() != "2" || winner.Move().Target().AssignmentID != targetByActor[p.actor] {
		t.Fatalf("wrong CAS winner or write count: %s %+v", p.actor, winner.Move())
	}
}

func TestMissingSourceRestartProofQuarantinesBeforeTargetApply(t *testing.T) {
	p := new(memoryPort)
	c := coordinator.New(p)
	a, _, _, s := start(t, c)
	stopped := reachSourceStopped(t, c, a, s.Checkpoint)
	m := stopped.Move()
	g, o := stepInput(t, m, false)
	o.Facts = topology.OldScopeRevoked | topology.OldRevocationVerified // no restart blocking proof
	q, err := c.Advance(context.Background(), a, stopped, topology.FenceSource, g, o)
	if err != nil || q.Move().Phase() != topology.SourceStopped || q.Move().Status() != topology.Quarantined || q.Move().Diagnostic() != topology.UntrustedSnapshot || q.Move().NextAction() != "" || p.op.State != (operations.State{Phase: "SOURCE_STOPPED", Status: "QUARANTINED"}) {
		t.Fatalf("missing proof advanced beyond last milestone: %+v, %v", q.Move(), err)
	}
	gm, om := stepInput(t, q.Move(), true)
	if next, err := c.Advance(context.Background(), a, q, topology.ApplyTarget, gm, om); !errors.Is(err, topology.Conflict) || next != (coordinator.Checkpoint{}) || p.advanceWrites != 4 {
		t.Fatalf("quarantine allowed apply: %+v, %v", next.Move(), err)
	}
}

func TestTargetVerificationNeedsLiveFenceAndOriginalAppliedEvidence(t *testing.T) {
	ctx := context.Background()
	p := new(memoryPort)
	c := coordinator.New(p)
	a, req, in, started := start(t, c)
	stopped := reachSourceStopped(t, c, a, started.Checkpoint)
	g, o := stepInput(t, stopped.Move(), true)
	o.Facts = topology.OldScopeRevoked | topology.OldRestartBlocked | topology.OldRevocationVerified
	fenced := accepted(t, c, a, stopped, topology.FenceSource, g, o)
	g, o = stepInput(t, fenced.Move(), true)
	ack := topology.RuntimeFence{Scope: o.Scope, AgentIncarnation: id(93), DocumentRevision: "9007199254740995", Activation: topology.Standby}
	o.Runtime = topology.RuntimeEvidence{Current: ack, Applied: ack}
	applied := accepted(t, c, a, fenced, topology.ApplyTarget, g, o)

	startAccess := a
	startAccess.OperationID = ""
	replayed, err := c.Start(ctx, startAccess, req, in)
	if err != nil || !replayed.Replayed || replayed.Operation != p.op || replayed.Checkpoint != (coordinator.Checkpoint{}) || p.startWrites != 1 {
		t.Fatalf("durable applied phase must replay without fabricating a planner cursor: %+v, %v", replayed, err)
	}
	g, o = stepInput(t, applied.Move(), true)
	o.Facts = topology.IndependentPath | topology.EgressVerified
	o.Runtime = topology.RuntimeEvidence{Current: ack, Probed: ack}
	if next, err := c.Advance(ctx, a, replayed.Checkpoint, topology.VerifyTarget, g, o); !errors.Is(err, topology.ScopeDenied) || next != (coordinator.Checkpoint{}) || p.advances != 5 {
		t.Fatalf("projection allowed Verify: %+v, %v", next.Move(), err)
	}
	o.Runtime.Probed.DocumentRevision = "9007199254740996"
	if next, err := c.Advance(ctx, a, applied, topology.VerifyTarget, g, o); !errors.Is(err, topology.StaleRevision) || next != (coordinator.Checkpoint{}) || p.advances != 5 {
		t.Fatalf("mismatched probe advanced: %+v, %v", next.Move(), err)
	}
	o.Runtime.Probed = ack
	bad := g
	bad.SourceFence.Binding.Generation = "7"
	if next, err := c.Advance(ctx, a, applied, topology.VerifyTarget, bad, o); !errors.Is(err, topology.StaleRevision) || next != (coordinator.Checkpoint{}) || p.advances != 5 {
		t.Fatalf("stale source fence advanced: %+v, %v", next.Move(), err)
	}
	verified := accepted(t, c, a, applied, topology.VerifyTarget, g, o)
	g, o = stepInput(t, verified.Move(), false)
	o.Runtime.Current = ack
	q := accepted(t, c, a, verified, topology.CommitMove, g, o)
	if m := q.Move(); m.Phase() != topology.TargetVerified || m.Status() != topology.Quarantined || m.NextAction() != "" {
		t.Fatalf("missing re-attestation allowed commit: %+v", m)
	}
}

func accepted(t *testing.T, c *coordinator.Coordinator, a coordinator.Access, p coordinator.Checkpoint, action topology.Action, g topology.MoveGuard, o topology.Observation) coordinator.Checkpoint {
	t.Helper()
	next, err := c.Advance(context.Background(), a, p, action, g, o)
	if err != nil || next.Move().Revision() != g.NextRevision {
		t.Fatalf("%s: %v, %v", action, next.Move().Revision(), err)
	}
	return next
}

func reachSourceStopped(t *testing.T, c *coordinator.Coordinator, a coordinator.Access, p coordinator.Checkpoint) coordinator.Checkpoint {
	t.Helper()
	g, o := reserveInput(p.Move())
	p = accepted(t, c, a, p, topology.ReserveTarget, g, o)
	g, o = stepInput(t, p.Move(), false)
	o.Facts = topology.TargetStaged | topology.TargetNoListener
	p = accepted(t, c, a, p, topology.StageTarget, g, o)
	g, o = stepInput(t, p.Move(), false)
	o.Facts = topology.OldRuntimeStopped
	return accepted(t, c, a, p, topology.StopSource, g, o)
}

func stepInput(t *testing.T, m topology.Move, sourceFenced bool) (topology.MoveGuard, topology.Observation) {
	t.Helper()
	r, err := strconv.ParseInt(m.Revision(), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	f := m.Fence()
	old := topology.StepScope{OperationID: m.OperationID(), Binding: f.Old, TopologyRevision: f.Source.Effective}
	target := topology.StepScope{OperationID: m.OperationID(), Binding: f.Reserved, TopologyRevision: m.TargetTopologyRevision()}
	g := topology.MoveGuard{Authorized: true, State: topology.Trusted, OperationID: m.OperationID(), ExpectedRevision: m.Revision(), CurrentRevision: m.Revision(), NextRevision: strconv.FormatInt(r+1, 10), Fence: f}
	if sourceFenced {
		g.SourceFence = old
	}
	o := topology.Observation{Scope: old}
	switch m.NextAction() {
	case topology.StageTarget, topology.ApplyTarget, topology.VerifyTarget, topology.CommitMove:
		o.Scope = target
	}
	return g, o
}
