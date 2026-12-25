//go:build linux

package assignment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func ctFixture(t *testing.T, name string, into any) {
	t.Helper()
	path := filepath.Join("..", "..", "fleet", "contracts", "v1", "ct", "fixtures", name)
	b, err := os.ReadFile(path)
	must(t, err)
	must(t, json.Unmarshal(b, into))
}

func TestCTEqualRevisionsDoNotCrossScope(t *testing.T) {
	var wire struct {
		Cases []struct{ Name, Wire string }
	}
	ctFixture(t, "wire.json", &wire)
	var ack struct{ IssuedOperationID, ExpectedRuntimeDigest string }
	ctFixture(t, "ack.json", &ack)
	if ack.IssuedOperationID == "" || ack.ExpectedRuntimeDigest == "" {
		t.Fatal("missing CT ACK context")
	}
	var golden struct {
		ScopeID, AgentIncarnation, DesiredGeneration, AppliedGeneration        string
		OperationID, TopologyRevision, DocumentRevision, RuntimeDigest, Status string
	}
	docs := map[string]Document{}
	for _, row := range wire.Cases {
		switch row.Name {
		case "local-applied-not-publish":
			must(t, json.Unmarshal([]byte(row.Wire), &golden))
		case "agent-a-scoped", "agent-b-scoped-same-numeric-revisions":
			// Project the already validated fixture; this is not a wire decoder.
			var d struct {
				NodeID, ChainID, AgentIncarnation, ProtocolVersion, DesiredRevision string
				Assignment                                                          struct{ AssignmentID, Generation, DocumentRevision, NextHop string }
			}
			must(t, json.Unmarshal([]byte(row.Wire), &d))
			if d.ProtocolVersion != "1" || d.Assignment.NextHop == "" {
				t.Fatalf("bad fixture %s", row.Name)
			}
			docs[row.Name] = Document{
				Scope: Scope{
					NodeID: d.NodeID, ChainID: d.ChainID, AssignmentID: d.Assignment.AssignmentID,
					Generation: d.Assignment.Generation, Incarnation: d.AgentIncarnation,
				},
				OperationID: ack.IssuedOperationID, TopologyRevision: d.DesiredRevision,
				DocumentRevision: d.Assignment.DocumentRevision, Artifact: d.Assignment.NextHop,
			}
		}
	}
	a, b := docs["agent-a-scoped"], docs["agent-b-scoped-same-numeric-revisions"]
	if !a.valid() || !b.valid() || a.Scope == b.Scope || a.Scope.NodeID == b.Scope.NodeID || a.Scope.ChainID == b.Scope.ChainID ||
		a.DocumentRevision != b.DocumentRevision || a.TopologyRevision != b.TopologyRevision || a.Scope.Generation != b.Scope.Generation {
		t.Fatal("CT equal-counter/different-scope controls are incomplete")
	}
	_, m, r := setup(t)
	stage(t, m, a)
	wantError(t, m.Stage(b.Scope), ErrScope)
	for name, alter := range map[string]func(*Scope){
		"other-chain":      func(s *Scope) { s.ChainID = b.Scope.ChainID },
		"other-assignment": func(s *Scope) { s.AssignmentID = b.Scope.AssignmentID },
		"other-node":       func(s *Scope) { s.NodeID = b.Scope.NodeID },
		"old-incarnation":  func(s *Scope) { s.Incarnation = b.Scope.Incarnation },
		"old-generation":   func(s *Scope) { s.Generation = "7" },
	} {
		t.Run(name, func(t *testing.T) {
			d := a
			alter(&d.Scope)
			wantError(t, m.Receive(a.Scope, d), ErrScope)
			_, err := m.Prepare(a.Scope, d.Cursor())
			wantError(t, err, ErrScope)
			_, err = m.Status(d.Scope)
			wantError(t, err, ErrScope)
		})
	}
	for _, c := range []Cursor{
		{Scope: a.Scope, Protocol: "0", Representation: "topology", DocumentRevision: a.DocumentRevision},
		{Scope: a.Scope, Protocol: "1", Representation: "other", DocumentRevision: a.DocumentRevision},
		{Scope: a.Scope, Protocol: "1", Representation: "topology", DocumentRevision: "9007199254740992"},
	} {
		_, err := m.Prepare(a.Scope, c)
		wantError(t, err, ErrStale)
	}
	if r.applies != 0 {
		t.Fatal("foreign cache or receipt triggered a runtime apply")
	}
	p := applied(t, m, a)
	d := p.Document
	if golden.Status != "APPLIED" || d.Scope.AssignmentID != golden.ScopeID || d.Scope.Incarnation != golden.AgentIncarnation ||
		d.Scope.Generation != golden.DesiredGeneration || d.Scope.Generation != golden.AppliedGeneration ||
		d.OperationID != golden.OperationID || d.TopologyRevision != golden.TopologyRevision || d.DocumentRevision != golden.DocumentRevision ||
		p.Digest != golden.RuntimeDigest || p.Digest != ack.ExpectedRuntimeDigest {
		t.Fatalf("local proof identity differs from CT ACK: %+v", p)
	}
}

func TestRuntimeCannotConfirmAStaleOperationOrRevision(t *testing.T) {
	for name, corrupt := range map[string]func(*Confirmation){
		"scope":     func(p *Confirmation) { p.Document.Scope = source.Scope },
		"operation": func(p *Confirmation) { p.Document.OperationID = source.OperationID },
		"document":  func(p *Confirmation) { p.Document.DocumentRevision = "28" },
		"topology":  func(p *Confirmation) { p.Document.TopologyRevision = "9007199254740992" },
		"digest":    func(p *Confirmation) { p.Digest = "" },
	} {
		t.Run(name, func(t *testing.T) {
			_, m, r := setup(t)
			stage(t, m, source)
			applied(t, m, source)
			target := targetDocument() // equal revision numbers, different binding
			stage(t, m, target)
			must(t, m.Fence(source.Scope))
			r.confirm = func(d Document) Confirmation {
				p := Confirmation{Document: d, Digest: "fixture-digest-b"}
				corrupt(&p)
				return p
			}
			p, err := m.Apply(prepare(t, m, target))
			wantError(t, err, ErrUnconfirmed)
			s, err := m.Status(target.Scope)
			must(t, err)
			if p != (Proof{}) || !s.Owner || s.AppliedDocumentRevision != "" || r.peak != 1 {
				t.Fatal("invalid runtime proof was published or lost the possible owner")
			}
			r.confirm = nil
			applied(t, m, target)
		})
	}
}
