package topology

import (
	"slices"
	"testing"
)

func TestLegacyStandbyNeedsActiveEdge(t *testing.T) {
	var legacy struct {
		TopologyMode Mode
		Desired      Graph
	}
	wire(t, "legacy-no-edge-or-inner-preserved", &legacy)
	direct := legacy.Desired
	routes, err := ReadRoutes(legacy.TopologyMode, direct)
	wantCode(t, err, "")
	if !slices.Equal(routes.ActivePath, []string{direct.RealNodeID}) || len(routes.StandbyPaths) != 0 {
		t.Fatalf("legacy direct read changed: %+v", routes)
	}
	var managed Graph
	wire(t, "new-chain-desired", &managed)
	for _, tc := range []struct {
		name    string
		bridges []string
	}{
		{"direct", nil},
		{"bridge-only", managed.BridgeNodeIDs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := direct
			g.BridgeNodeIDs = tc.bridges
			g.StandbyEdgeNodeIDs = managed.StandbyEdgeNodeIDs
			got, err := ReadRoutes(legacy.TopologyMode, g)
			wantCode(t, err, InvalidGraph)
			if got.ActivePath != nil || got.StandbyPaths != nil {
				t.Fatalf("invalid graph returned routes: %+v", got)
			}
		})
	}
}

func TestFenceRequiresCurrentSourceStop(t *testing.T) {
	var v moveVectors
	fixture(t, "move-transition.json", &v)
	m, _ := startMove(t, true, false)
	m = reach(t, m, SourceStopped, v)
	o := proofs(m, FenceSource, "sourceRevoked", "sourceRestartBlocked", "revocationVerified")
	t.Run("missing", func(t *testing.T) {
		g := guarded(t, m)
		g.SourceFence = StepScope{}
		next, err := m.Advance(FenceSource, g, o)
		wantCode(t, err, "")
		if next.Phase() != SourceStopped || next.Status() != Quarantined || next.Diagnostic() != UntrustedSnapshot || next.NextAction() != "" {
			t.Fatalf("missing stop proof advanced or did not quarantine: %s/%s (%v)", next.Phase(), next.Status(), next.Diagnostic())
		}
	})
	t.Run("stale", func(t *testing.T) {
		g := guarded(t, m)
		g.SourceFence.Binding.Generation = "7"
		next, err := m.Advance(FenceSource, g, o)
		wantCode(t, err, StaleRevision)
		if next != m {
			t.Fatal("stale stop proof changed the move")
		}
	})
	t.Run("fresh", func(t *testing.T) {
		next, err := m.Advance(FenceSource, guarded(t, m), o)
		wantCode(t, err, "")
		if next.Phase() != SourceFenced || next.NextAction() != ApplyTarget || next.Target() != m.Target() {
			t.Fatalf("valid proof did not fence the source with the original reservation: %s/%s", next.Phase(), next.Status())
		}
	})
}

func TestMoveSafetyObservationCannotBeReused(t *testing.T) {
	var v moveVectors
	fixture(t, "move-transition.json", &v)
	m, _ := startMove(t, true, false)
	fenced := reach(t, m, SourceFenced, v)
	advance := func(m Move, a Action, o Observation) Move {
		t.Helper()
		next, err := m.Advance(a, guarded(t, m), o)
		wantCode(t, err, "")
		if next.Phase() != m.Phase() || next.Fence() != m.Fence() || next.Target() != m.Target() || next.OperationID() != m.OperationID() || next.Revision() == m.Revision() {
			t.Fatalf("%s changed milestone or reservation, or did not advance operation revision", a)
		}
		return next
	}
	oldPause := proofs(fenced, PauseMove, "resumeSafe")
	paused := advance(fenced, PauseMove, oldPause)
	if paused.Status() != Paused {
		t.Fatal("expected pause")
	}
	oldRetry := proofs(paused, RetryMove, "resumeSafe")
	running := advance(paused, RetryMove, oldRetry)
	if running.Status() != Running {
		t.Fatal("expected resume")
	}
	repaused := advance(running, PauseMove, proofs(running, PauseMove, "resumeSafe"))
	applied := reach(t, running, TargetApplied, v)
	appliedPaused := advance(applied, PauseMove, proofs(applied, PauseMove, "resumeSafe"))
	wrongPhase := proofs(appliedPaused, RetryMove, "resumeSafe")
	wrongPhase.ResumeAt.Phase = SourceFenced
	unbound := proofs(appliedPaused, RetryMove, "resumeSafe")
	unbound.ResumeAt = ResumeCheckpoint{}
	for _, tc := range []struct {
		name string
		m    Move
		a    Action
		o    Observation
	}{
		{"old pause at same milestone", running, PauseMove, oldPause},
		{"old retry at same milestone", repaused, RetryMove, oldRetry},
		{"old retry at new milestone", appliedPaused, RetryMove, oldRetry},
		{"wrong milestone at current revision", appliedPaused, RetryMove, wrongPhase},
		{"unbound retry fact", appliedPaused, RetryMove, unbound},
		{"retry fact cannot authorize pause", running, PauseMove, proofs(running, RetryMove, "resumeSafe")},
		{"pause fact cannot authorize retry", repaused, RetryMove, proofs(repaused, PauseMove, "resumeSafe")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, err := tc.m.Advance(tc.a, guarded(t, tc.m), tc.o)
			wantCode(t, err, StaleRevision)
			if next != tc.m {
				t.Fatal("replayed proof changed the move")
			}
		})
	}
	if next := advance(appliedPaused, RetryMove, proofs(appliedPaused, RetryMove, "resumeSafe")); next.NextAction() != VerifyTarget {
		t.Fatal("fresh retry did not resume at the last applied milestone")
	}
}

func TestTargetIntentRevisionMustAdvanceEffective(t *testing.T) {
	var v moveVectors
	fixture(t, "move-transition.json", &v)
	const effective = "9007199254740993"
	for _, tc := range []struct {
		name, desired, issued string
		want                  Code
	}{
		{"equal to effective and desired", effective, effective, Conflict},
		{"advances effective but trails desired", "9007199254740995", "9007199254740994", Conflict},
		{"equal to newer desired", "9007199254740995", "9007199254740995", ""},
		{"advances both counters", effective, "18446744073709551616", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, in := twoChains(t)
			in.Target.Stamp.Effective = effective
			in.Target.Stamp.Desired, req.ExpectedTargetRevision = tc.desired, tc.desired
			p, err := PreviewMove(req, in)
			wantCode(t, err, "")
			var op struct{ OperationID string }
			wire(t, "move-failed-after-fence", &op)
			m, err := p.Begin(op.OperationID, "1")
			wantCode(t, err, "")
			r := candidate(v)
			r.TargetTopologyRevision = tc.issued
			o := proofs(m, ReserveTarget)
			o.Reservation = &r
			next, err := m.Advance(ReserveTarget, guarded(t, m), o)
			wantCode(t, err, tc.want)
			if tc.want != "" {
				if next != m {
					t.Fatal("rejected target revision changed the move")
				}
			} else if next.Phase() != Reserved || next.TargetTopologyRevision() != tc.issued || next.Fence().Target.Desired != tc.desired {
				t.Fatalf("valid target intent did not reserve independently of request CAS: %s, %q, %q", next.Phase(), next.TargetTopologyRevision(), next.Fence().Target.Desired)
			}
		})
	}
}
