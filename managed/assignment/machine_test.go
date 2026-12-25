//go:build linux

package assignment

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

var source = Document{
	Scope: Scope{
		NodeID: "c7000000-0000-4000-8000-000000000014", ChainID: "c7000000-0000-4000-8000-000000000001",
		AssignmentID: "c7000000-0000-4000-8000-000000000021", Incarnation: "c7000000-0000-4000-8000-000000000041",
		Generation: "8",
	},
	OperationID: "c7000000-0000-4000-8000-000000000051", TopologyRevision: "9007199254740993",
	DocumentRevision: "29", Artifact: "fixture-a",
}

// Track all active scopes instead of overwriting one slot: an erroneous start
// of another generation must be observable, not hidden by the fake.
type fakeRuntime struct {
	active     map[Scope]Document
	peak       int
	applies    int
	applyError error
	confirm    func(Document) Confirmation
	fence      func(Scope) FenceEvidence
	fenceError error
	blocked    map[Scope]bool
	revoked    map[Scope]bool
}

func (r *fakeRuntime) Apply(d Document) (Confirmation, error) {
	r.applies++
	if r.blocked[d.Scope] || r.revoked[d.Scope] {
		return Confirmation{}, errors.New("fake old runtime fenced")
	}
	if r.applyError != nil {
		return Confirmation{}, r.applyError
	}
	r.active[d.Scope] = d
	r.peak = max(r.peak, len(r.active))
	if r.confirm != nil {
		return r.confirm(d), nil
	}
	return Confirmation{Document: d, Digest: "fixture-digest-a"}, nil
}

func (r *fakeRuntime) Fence(s Scope) (FenceEvidence, error) {
	if r.fenceError != nil {
		return FenceEvidence{}, r.fenceError
	}
	p := FenceEvidence{Scope: s, Stopped: true, Revoked: true, RestartBlocked: true}
	if r.fence != nil {
		p = r.fence(s)
	}
	if p.Scope == s {
		if p.Stopped {
			delete(r.active, s)
		}
		r.blocked[s] = r.blocked[s] || p.RestartBlocked
		r.revoked[s] = r.revoked[s] || p.Revoked
	}
	return p, nil
}

func setup(t *testing.T) (string, *Machine, *fakeRuntime) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	must(t, os.Mkdir(dir, 0o700))
	r := &fakeRuntime{active: map[Scope]Document{}, blocked: map[Scope]bool{}, revoked: map[Scope]bool{}}
	m, err := Create(dir, source.Scope.NodeID, r)
	must(t, err)
	t.Cleanup(func() { _ = m.Close() })
	return dir, m, r
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func prepare(t *testing.T, m *Machine, d Document) Attempt {
	t.Helper()
	a, err := m.Prepare(d.Scope, d.Cursor())
	must(t, err)
	return a
}

func stage(t *testing.T, m *Machine, d Document) {
	t.Helper()
	must(t, m.Stage(d.Scope))
	must(t, m.Receive(d.Scope, d))
}

func TestStageAndReceiptDoNotApply(t *testing.T) {
	_, m, r := setup(t)
	must(t, m.Stage(source.Scope))
	if _, ok := m.Cursor(source.Scope); ok {
		t.Fatal("stage created a receipt")
	}
	must(t, m.Receive(source.Scope, source))
	state, err := m.Status(source.Scope)
	must(t, err)
	if state.ReceivedDocumentRevision != source.DocumentRevision || state.AppliedDocumentRevision != "" ||
		r.applies != 0 || len(r.active) != 0 {
		t.Fatalf("receipt started runtime or fabricated applied proof: %+v", state)
	}
	p, err := m.Apply(prepare(t, m, source))
	must(t, err)
	if p.Document != source || p.Digest != "fixture-digest-a" || p.VerifiedAt.IsZero() || r.active[source.Scope] != source {
		t.Fatalf("apply did not confirm the exact document: %+v", p)
	}
	state, err = m.Status(source.Scope)
	must(t, err)
	if state.AppliedDocumentRevision != "29" || state.AppliedTopologyRevision != "9007199254740993" {
		t.Fatalf("applied document and topology revisions were conflated: %+v", state)
	}
}

func targetDocument() Document {
	d := source
	d.Scope.ChainID = "c7000000-0000-4000-8000-000000000002"
	d.Scope.AssignmentID = "c7000000-0000-4000-8000-000000000023"
	d.Scope.Generation = "10"
	d.Scope.Incarnation = "c7000000-0000-4000-8000-000000000049"
	d.OperationID = "c7000000-0000-4000-8000-000000000059"
	d.Artifact = "fixture-b"
	return d
}

func applied(t *testing.T, m *Machine, d Document) Proof {
	t.Helper()
	p, err := m.Apply(prepare(t, m, d))
	must(t, err)
	if p.Document != d {
		t.Fatalf("wrong apply proof: %+v, want %+v", p.Document, d)
	}
	return p
}

func wantError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestTargetWaitsForOneCompleteFence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*FenceEvidence)
	}{
		{"still-running", func(p *FenceEvidence) { p.Stopped = false }},
		{"not-revoked", func(p *FenceEvidence) { p.Revoked = false }},
		{"restart-not-blocked", func(p *FenceEvidence) { p.RestartBlocked = false }},
		{"wrong-generation", func(p *FenceEvidence) { p.Scope.Generation = "7" }},
		{"wrong-chain", func(p *FenceEvidence) { p.Scope.ChainID = targetDocument().Scope.ChainID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, m, r := setup(t)
			stage(t, m, source)
			applied(t, m, source)
			old := prepare(t, m, source)
			target := targetDocument() // same topology and document revisions as source
			stage(t, m, target)
			_, err := m.Prepare(target.Scope, target.Cursor())
			wantError(t, err, ErrBlocked)
			r.fence = func(s Scope) FenceEvidence {
				p := FenceEvidence{Scope: s, Stopped: true, Revoked: true, RestartBlocked: true}
				tc.alter(&p)
				return p
			}
			wantError(t, m.Fence(source.Scope), ErrUnconfirmed)
			_, err = m.Prepare(target.Scope, target.Cursor())
			wantError(t, err, ErrBlocked)
			_, err = m.Prepare(source.Scope, source.Cursor())
			wantError(t, err, ErrBlocked)
			p, err := m.Apply(old)
			wantError(t, err, ErrStale)
			if p != (Proof{}) || r.applies != 1 || r.active[target.Scope] != (Document{}) {
				t.Fatal("an incomplete fence permitted an old or target apply")
			}
			r.fence = nil
			must(t, m.Fence(source.Scope))
			b := prepare(t, m, target)
			_, err = m.Apply(old)
			wantError(t, err, ErrStale)
			_, err = m.Prepare(target.Scope, source.Cursor())
			wantError(t, err, ErrScope)
			p, err = m.Apply(b)
			must(t, err)
			if p.Document != target {
				t.Fatal("target lost its ticket or received proof from another chain")
			}
			wantError(t, m.Stage(source.Scope), ErrStale)
			must(t, m.Fence(source.Scope)) // exact duplicate cannot affect target
			if r.peak != 1 || len(r.active) != 1 || r.active[target.Scope] != target ||
				!r.revoked[source.Scope] || !r.blocked[source.Scope] {
				t.Fatalf("wrong runtime overlap or fencing: %+v", r)
			}
		})
	}
}
