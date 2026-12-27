package topology

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

func twoChains(t *testing.T) (MoveRequest, MoveSnapshot) {
	t.Helper()
	var req MoveRequest
	wire(t, "move-edge-to-standby", &req)
	var g Graph
	wire(t, "new-chain-desired", &g)
	var source, target Assignment
	wire(t, "source-edge-assignment", &source)
	wire(t, "other-chain-same-local-id", &target)
	var graph struct{ Assignments []Assignment }
	fixture(t, "graph.json", &graph)
	all := graph.Assignments
	for i, a := range all {
		if a.NodeID == source.NodeID {
			all[i] = source
		}
	}
	// B has its own existing active edge and a disjoint real/bridge path.
	bReal := "c7000000-0000-4000-8000-000000000031"
	b := Graph{RealNodeID: bReal, ActiveEdgeNodeID: target.NodeID, BridgeNodeIDs: []string{target.NextHop}}
	all = append(all, target,
		Assignment{Binding: Binding{bReal, target.ChainID, "c7000000-0000-4000-8000-000000000031", "1"}, Role: Real},
		Assignment{Binding: Binding{target.NextHop, target.ChainID, "c7000000-0000-4000-8000-000000000032", "1"}, Role: Bridge, Position: new(int), NextHop: bReal})
	inventory := make(Inventory)
	for _, a := range all {
		inventory[a.NodeID] = true
	}
	return req, MoveSnapshot{
		Source:         ChainSnapshot{Mode: Managed, Graph: g, Stamp: ChainStamp{source.ChainID, req.ExpectedSourceRevision, req.ExpectedSourceRevision, ""}},
		Target:         ChainSnapshot{Mode: Managed, Graph: b, Stamp: ChainStamp{target.ChainID, req.ExpectedTargetRevision, req.ExpectedTargetRevision, ""}},
		ExpectedSource: source.Binding, Inventory: inventory, Effective: all, State: Trusted, Authorized: true,
	}
}

func TestCTMovePreview(t *testing.T) {
	var vectors struct {
		Cases []struct {
			Name                                                               string
			Cached                                                             json.RawMessage
			SourceActivation                                                   Activation
			WithoutReplacement                                                 bool
			BodyOverrides                                                      json.RawMessage
			HeaderOverrides                                                    map[string]*string
			SourceAuthorized, TargetAuthorized, TargetAvailable, SourceTrusted *bool
			Expected                                                           struct {
				Code  Code
				Phase Phase
			}
		}
	}
	fixture(t, "move-request.json", &vectors)
	for _, c := range vectors.Cases {
		// Idempotency store/replay and literal HTTP headers belong to E02/transport.
		if c.Cached != nil || c.HeaderOverrides != nil {
			continue
		}
		t.Run(c.Name, func(t *testing.T) {
			req, in := twoChains(t)
			if c.BodyOverrides != nil {
				decode(t, c.BodyOverrides, &req)
			}
			if c.WithoutReplacement {
				req.SourceReplacementNodeID = ""
			}
			if c.SourceActivation == Standby {
				g := &in.Source.Graph
				g.ActiveEdgeNodeID, g.StandbyEdgeNodeIDs[0] = g.StandbyEdgeNodeIDs[0], g.ActiveEdgeNodeID
				for i := range in.Effective {
					a := &in.Effective[i]
					if a.NodeID == g.ActiveEdgeNodeID {
						a.Activation = Active
					}
					if a.Binding == in.ExpectedSource {
						a.Activation = Standby
					}
				}
			}
			if c.TargetAvailable != nil && !*c.TargetAvailable {
				in.State = Missing
			}
			if c.SourceTrusted != nil && !*c.SourceTrusted {
				in.State = Untrusted
			}
			if c.SourceAuthorized != nil && !*c.SourceAuthorized || c.TargetAuthorized != nil && !*c.TargetAuthorized {
				in.Authorized = false
			}
			p, err := PreviewMove(req, in)
			wantCode(t, err, c.Expected.Code)
			if err != nil {
				if !reflect.DeepEqual(p, MovePlan{}) {
					t.Fatal("invalid preview returned a plan")
				}
				return
			}
			if p.Phase() != c.Expected.Phase || p.TargetNextHop() != in.Target.Graph.BridgeNodeIDs[0] ||
				p.Replacement().NodeID != req.SourceReplacementNodeID {
				t.Fatalf("unexpected preview: %+v", p)
			}
		})
	}
}

func TestExplicitActivationNeedsCurrentCommittedStandby(t *testing.T) {
	var v moveVectors
	fixture(t, "move-transition.json", &v)
	m, in := startMove(t, true, true)
	m = reach(t, m, TargetVerified, v)
	_, err := m.PlanActivation(ActivationSnapshot{State: Trusted, Authorized: true})
	wantCode(t, err, Conflict)
	committed := reach(t, m, Committed, v)
	b := in.Target
	target := committed.Target()
	b.Graph.StandbyEdgeNodeIDs = []string{target.NodeID}
	b.Stamp.Effective = committed.TargetTopologyRevision()
	b.Stamp.Desired = committed.TargetTopologyRevision()
	incumbent := findAssignment(in.Effective, b.Stamp.ChainID, b.Graph.ActiveEdgeNodeID)
	var effective []Assignment
	for _, a := range in.Effective {
		if a.Binding != in.ExpectedSource {
			if a.Binding == committed.Fence().Replacement {
				a.Activation = Active
			}
			effective = append(effective, a)
		}
	}
	effective = append(effective, target)
	o := proofs(committed, CommitMove)
	snapshot := ActivationSnapshot{Chain: b, Expected: b.Stamp, State: Trusted, Authorized: true,
		Inventory: in.Inventory, Effective: effective, Issued: o.Runtime.Current}
	plan, err := committed.PlanActivation(snapshot)
	wantCode(t, err, "")
	if plan.Promote != target.Binding || plan.Demote != incumbent.Binding || plan.Expected != snapshot.Expected {
		t.Fatalf("bad activation plan: %+v", plan)
	}
	if committed.Target().Activation != Standby || b.Graph.ActiveEdgeNodeID != incumbent.NodeID {
		t.Fatal("activation planning changed effective topology")
	}
	for _, tc := range []struct {
		name  string
		alter func(*ActivationSnapshot)
		code  Code
	}{
		{"old issued document", func(s *ActivationSnapshot) { s.Issued.DocumentRevision = "9007199254740994" }, StaleRevision},
		{"new desired revision", func(s *ActivationSnapshot) { s.Chain.Stamp.Desired = "9007199254740996" }, StaleRevision},
		{"source still effective", func(s *ActivationSnapshot) {
			s.Effective = append(slices.Clone(s.Effective), findAssignment(in.Effective, in.Source.Stamp.ChainID, in.ExpectedSource.NodeID))
		}, InvalidGraph},
		{"standby not yet effective", func(s *ActivationSnapshot) { s.Effective = s.Effective[:len(s.Effective)-1] }, InvalidGraph},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := snapshot
			tc.alter(&s)
			p, err := committed.PlanActivation(s)
			wantCode(t, err, tc.code)
			if p != (ActivationPlan{}) {
				t.Fatal("invalid activation returned a proposal")
			}
		})
	}
}

func TestRetryAfterFenceUsesSameReservation(t *testing.T) {
	var v moveVectors
	fixture(t, "move-transition.json", &v)
	m, _ := startMove(t, true, false)
	m = reach(t, m, SourceFenced, v)
	paused, err := m.Advance(PauseMove, guarded(t, m), proofs(m, PauseMove, "resumeSafe"))
	wantCode(t, err, "")
	stale := guarded(t, paused)
	stale.ExpectedRevision = m.Revision()
	rejected, err := paused.Advance(RetryMove, stale, proofs(paused, RetryMove, "resumeSafe"))
	wantCode(t, err, StaleRevision)
	if rejected != paused {
		t.Fatal("stale retry mutated pause")
	}
	resumed, err := paused.Advance(RetryMove, guarded(t, paused), proofs(paused, RetryMove, "resumeSafe"))
	wantCode(t, err, "")
	if resumed.OperationID() != m.OperationID() || resumed.Phase() != SourceFenced || resumed.Target() != m.Target() || resumed.NextAction() != ApplyTarget {
		t.Fatalf("wrong resume: %+v", resumed)
	}
	if committed := reach(t, resumed, Committed, v); committed.Target() != m.Target() {
		t.Fatal("retry replaced target reservation")
	}
}

func TestMoveRejectsStaleSourceGeneration(t *testing.T) {
	req, in := twoChains(t)
	in.ExpectedSource.Generation = "7"
	_, err := PreviewMove(req, in)
	wantCode(t, err, StaleRevision)
}

type moveVectors struct {
	MoveOperation, TargetAssignmentID      string
	IssuedGenerations, PriorCredentialRefs []string
	ReservationCandidate                   struct {
		Generation string
		Credential struct {
			Ref string
			Binding
		}
	}
	Cases []struct {
		Name                          string
		Phase                         Phase
		Action                        Action
		State                         Status
		Evidence                      []string
		SourceActive, SourcePublished bool
		Reservation                   json.RawMessage
		Expected                      struct {
			Phase            Phase
			Status           Status
			Code             Code
			TargetActivation Activation
		}
	}
}

func startMove(t *testing.T, active, published bool) (Move, MoveSnapshot) {
	t.Helper()
	req, in := twoChains(t)
	if !active {
		req.SourceReplacementNodeID = ""
		g := &in.Source.Graph
		g.ActiveEdgeNodeID, g.StandbyEdgeNodeIDs[0] = g.StandbyEdgeNodeIDs[0], g.ActiveEdgeNodeID
		for i := range in.Effective {
			a := &in.Effective[i]
			if a.NodeID == g.ActiveEdgeNodeID {
				a.Activation = Active
			}
			if a.Binding == in.ExpectedSource {
				a.Activation = Standby
			}
		}
	}
	if published {
		in.Source.Stamp.Published = in.Source.Stamp.Effective
	}
	p, err := PreviewMove(req, in)
	wantCode(t, err, "")
	var op struct{ OperationID string }
	wire(t, "move-failed-after-fence", &op)
	m, err := p.Begin(op.OperationID, "1")
	wantCode(t, err, "")
	return m, in
}

func candidate(v moveVectors) Reservation {
	return Reservation{
		Generation:              v.ReservationCandidate.Generation,
		TargetAssignmentID:      v.TargetAssignmentID,
		TargetTopologyRevision:  "9007199254740994",
		Credential:              &Credential{Ref: v.ReservationCandidate.Credential.Ref, Binding: v.ReservationCandidate.Credential.Binding},
		HighestIssuedGeneration: v.IssuedGenerations[len(v.IssuedGenerations)-1],
		PriorCredentialRefs:     slices.Clone(v.PriorCredentialRefs),
	}
}

func guarded(t *testing.T, m Move) MoveGuard {
	t.Helper()
	r, err := strconv.Atoi(m.Revision())
	if err != nil {
		t.Fatal(err)
	}
	return MoveGuard{Authorized: true, State: Trusted, OperationID: m.OperationID(),
		ExpectedRevision: m.Revision(), CurrentRevision: m.Revision(), NextRevision: strconv.Itoa(r + 1),
		Fence: m.Fence(), SourceFence: scopeFor(m, FenceSource)}
}

func scopeFor(m Move, a Action) StepScope {
	f := m.Fence()
	b, r := f.Old, f.Source.Effective
	switch a {
	case StageTarget, ApplyTarget, VerifyTarget, CommitMove:
		b, r = f.Reserved, m.TargetTopologyRevision()
	case ReplaceSource:
		b, r = f.Replacement, "9007199254740994"
	}
	return StepScope{m.OperationID(), b, r}
}

func proofs(m Move, a Action, labels ...string) Observation {
	o := Observation{Scope: scopeFor(m, a)}
	id := RuntimeFence{o.Scope, "c7000000-0000-4000-8000-000000000041", "9007199254740995", Standby}
	if a == ReplaceSource {
		id.Activation = Active
	}
	o.Runtime.Current = id
	o.ReplacementSource = m.Fence().Source
	o.ReplacementSource.Desired, o.ReplacementSource.Effective = "9007199254740994", "9007199254740994"
	for _, s := range labels {
		switch s {
		case "targetStaged":
			o.Facts |= TargetStaged
		case "targetNoListener":
			o.Facts |= TargetNoListener
		case "replacementApplied", "targetAppliedAck":
			o.Runtime.Applied = id
		case "replacementProbed", "independentTargetProbes":
			o.Runtime.Probed = id
			o.Facts |= IndependentPath
		case "sourcePublishedReplacement":
			o.ReplacementSource.Published = o.ReplacementSource.Effective
		case "sourceStopped":
			o.Facts |= OldRuntimeStopped
		case "sourceRevoked":
			o.Facts |= OldScopeRevoked
		case "sourceRestartBlocked":
			o.Facts |= OldRestartBlocked
		case "revocationVerified":
			o.Facts |= OldRevocationVerified
		case "targetEgressVerified":
			o.Facts |= EgressVerified
		case "resumeSafe":
			o.Facts |= SafeToResume
			o.ResumeAt = ResumeCheckpoint{Action: a, Phase: m.Phase(), OperationRevision: m.Revision()}
		}
	}
	return o
}

func reach(t *testing.T, m Move, phase Phase, v moveVectors) Move {
	t.Helper()
	for m.Phase() != phase {
		a := m.NextAction()
		var o Observation
		switch a {
		case ReserveTarget:
			o = proofs(m, a)
			r := candidate(v)
			o.Reservation = &r
		case StageTarget:
			o = proofs(m, a, "targetStaged", "targetNoListener")
		case ReplaceSource:
			o = proofs(m, a, "replacementApplied", "replacementProbed")
			if m.Fence().Source.Published != "" {
				o.ReplacementSource.Published = o.ReplacementSource.Effective
			}
		case StopSource:
			o = proofs(m, a, "sourceStopped")
		case FenceSource:
			o = proofs(m, a, "sourceRevoked", "sourceRestartBlocked", "revocationVerified")
		case ApplyTarget:
			o = proofs(m, a, "targetAppliedAck")
		case VerifyTarget:
			o = proofs(m, a, "independentTargetProbes", "targetEgressVerified")
		case CommitMove:
			o = proofs(m, a)
		default:
			t.Fatalf("cannot reach %s from %s (%s)", phase, m.Phase(), m.Status())
		}
		next, err := m.Advance(a, guarded(t, m), o)
		wantCode(t, err, "")
		if next.Phase() == m.Phase() {
			t.Fatalf("did not advance %s: %v", a, next.Diagnostic())
		}
		m = next
	}
	return m
}

func TestCTMoveTransitions(t *testing.T) {
	var v moveVectors
	fixture(t, "move-transition.json", &v)
	for _, c := range v.Cases {
		if c.Action == "abort" || c.Action == "rollback" {
			continue
		} // separate recovery planner not in this slice
		t.Run(c.Name, func(t *testing.T) {
			m, in := startMove(t, c.SourceActive, c.SourcePublished)
			m = reach(t, m, c.Phase, v)
			switch c.State {
			case Paused:
				var err error
				m, err = m.Advance(PauseMove, guarded(t, m), proofs(m, PauseMove, "resumeSafe"))
				wantCode(t, err, "")
			case Quarantined:
				var err error
				m, err = m.Advance(ApplyTarget, guarded(t, m), proofs(m, ApplyTarget))
				wantCode(t, err, "")
			}
			o := proofs(m, c.Action, c.Evidence...)
			g := guarded(t, m)
			if c.Reservation != nil {
				r := candidate(v)
				decode(t, c.Reservation, &r)
				o.Reservation = &r
			}
			if c.Action == RetryMove && !slices.Contains(c.Evidence, "sourceFenceStillValid") {
				g.SourceFence = StepScope{}
			}
			if c.Action == CommitMove {
				if !slices.Contains(c.Evidence, "cas") {
					g.ExpectedRevision = "0"
				}
				g.Authorized = slices.Contains(c.Evidence, "currentScope")
			}
			next, err := m.Advance(c.Action, g, o)
			if c.Expected.Status == Quarantined {
				wantCode(t, err, "")
				if next.Diagnostic() != c.Expected.Code {
					t.Fatalf("diagnostic %s; want %s", next.Diagnostic(), c.Expected.Code)
				}
			} else {
				wantCode(t, err, c.Expected.Code)
			}
			if err != nil && next != m {
				t.Fatal("rejected input changed the plan")
			}
			if c.Expected.Phase != "" && (next.Phase() != c.Expected.Phase || next.Status() != c.Expected.Status) {
				t.Fatalf("got %s/%s; want %s/%s", next.Phase(), next.Status(), c.Expected.Phase, c.Expected.Status)
			}
			if c.Action == RetryMove && next.Fence() != m.Fence() {
				t.Fatal("retry changed reservation/bindings")
			}
			if c.Expected.TargetActivation != "" {
				target := next.Target()
				if target.Activation != c.Expected.TargetActivation || target.ChainID != in.Target.Stamp.ChainID || target.NextHop != in.Target.Graph.BridgeNodeIDs[0] {
					t.Fatalf("bad target: %+v", target)
				}
			}
			if in.Target.Graph.ActiveEdgeNodeID == in.ExpectedSource.NodeID {
				t.Fatal("planner changed B's active edge")
			}
		})
	}
}

func TestMoveRejectsStaleEvidenceWithoutAdvancing(t *testing.T) {
	var v moveVectors
	fixture(t, "move-transition.json", &v)
	m, _ := startMove(t, true, false)
	m = reach(t, m, TargetApplied, v)
	for _, tc := range []struct {
		name  string
		alter func(*MoveGuard, *Observation)
	}{
		{"old source generation", func(g *MoveGuard, _ *Observation) { g.Fence.Old.Generation = "7" }},
		{"old target revision", func(g *MoveGuard, _ *Observation) { g.Fence.Target.Effective = "9007199254740992" }},
		{"different operation", func(g *MoveGuard, _ *Observation) { g.OperationID = "c7000000-0000-4000-8000-000000000052" }},
		{"foreign observation", func(_ *MoveGuard, o *Observation) { o.Scope.Binding.ChainID = "c7000000-0000-4000-8000-000000000001" }},
		{"stale probe", func(_ *MoveGuard, o *Observation) { o.Runtime.Probed.DocumentRevision = "9007199254740994" }},
		{"stale applied generation", func(_ *MoveGuard, o *Observation) { o.Runtime.Current.Scope.Binding.Generation = "9" }},
		{"incarnation changed", func(_ *MoveGuard, o *Observation) {
			o.Runtime.Current.AgentIncarnation = "c7000000-0000-4000-8000-000000000042"
		}},
		{"stale source fence proof", func(g *MoveGuard, _ *Observation) { g.SourceFence.Binding.Generation = "7" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, o := guarded(t, m), proofs(m, VerifyTarget, "independentTargetProbes", "targetEgressVerified")
			tc.alter(&g, &o)
			next, err := m.Advance(VerifyTarget, g, o)
			wantCode(t, err, StaleRevision)
			if next != m {
				t.Fatal("stale attempt changed the plan")
			}
		})
	}
	if next := reach(t, m, Committed, v); next.Status() != Succeeded {
		t.Fatal("fresh follow-up did not commit")
	}
}

func TestMoveMissingCurrentRuntimeProofQuarantinesAtLastMilestone(t *testing.T) {
	var v moveVectors
	fixture(t, "move-transition.json", &v)
	for _, c := range []struct {
		phase  Phase
		action Action
	}{{SourceFenced, ApplyTarget}, {TargetApplied, VerifyTarget}, {TargetVerified, CommitMove}} {
		t.Run(string(c.action), func(t *testing.T) {
			m, _ := startMove(t, true, false)
			m = reach(t, m, c.phase, v)
			o := proofs(m, c.action, "targetAppliedAck", "independentTargetProbes", "targetEgressVerified")
			o.Runtime.Current = RuntimeFence{}
			next, err := m.Advance(c.action, guarded(t, m), o)
			wantCode(t, err, "")
			if next.Phase() != c.phase || next.Status() != Quarantined || next.NextAction() != "" {
				t.Fatalf("uncertainty advanced past %s: %+v", c.phase, next)
			}
		})
	}
}
