package enrollment

import (
	"context"
	"testing"
)

func pending(t *testing.T) (*Service, *memoryRepo, ApprovalGuard, ApprovalAuthority) {
	t.Helper()
	svc, repo, _, e := setup(t)
	s, err := svc.Enroll(context.Background(), nodeA, e)
	if err != nil {
		t.Fatalf("setup enroll: %v", err)
	}
	return svc, repo, ApprovalGuard{Identity: e.CSR.Identity, Revision: s.Revision}, ApprovalAuthority{
		Authenticated: true, Role: "operator", AllowedNodeID: nodeA, CSRFValid: true,
	}
}

func TestApproveTransitionsOnlyToUnassigned(t *testing.T) {
	svc, repo, guard, auth := pending(t)
	before := repo.nodes[nodeA]
	s, err := svc.Approve(context.Background(), nodeA, guard, auth)
	want := State{NodeID: nodeA, Status: Unassigned, Revision: 2}
	if err != nil || s != want {
		t.Fatalf("approve = %+v, %v; want %+v", s, err, want)
	}
	before.State = want
	if repo.nodes[nodeA] != before || !repo.invites["row-a"].Consumed {
		t.Fatal("approval changed the verified binding or invite")
	}
	for _, rev := range []uint64{1, 2} {
		guard.Revision = rev
		wantErr := ErrStaleRevision
		if rev == 2 {
			wantErr = ErrConflict
		}
		got, err := svc.Approve(context.Background(), nodeA, guard, auth)
		if err != wantErr || got != (State{}) || repo.nodes[nodeA] != before {
			t.Fatalf("approval replay at revision %d: %+v, %v", rev, got, err)
		}
	}
}

func TestApproveRequiresOperatorNodeScopeAndCSRFBeforeLookup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ApprovalAuthority)
		want   error
	}{
		{"not authenticated", func(a *ApprovalAuthority) { a.Authenticated = false }, ErrUnauthenticated},
		{"read only", func(a *ApprovalAuthority) { a.Role = "read-only" }, ErrScopeDenied},
		{"support", func(a *ApprovalAuthority) { a.Role = "user-support" }, ErrScopeDenied},
		{"local admin", func(a *ApprovalAuthority) { a.Role = "local-admin" }, ErrScopeDenied},
		{"missing csrf", func(a *ApprovalAuthority) { a.CSRFValid = false }, ErrScopeDenied},
		{"missing scope", func(a *ApprovalAuthority) { a.AllowedNodeID = "" }, ErrScopeDenied},
		{"foreign node", func(a *ApprovalAuthority) { a.AllowedNodeID = nodeB }, ErrScopeDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, guard, auth := pending(t)
			tc.change(&auth)
			guard.Revision++
			svc := New(noAccessRepo{t}, nil)
			s, err := svc.Approve(context.Background(), nodeA, guard, auth)
			if err != tc.want || s != (State{}) {
				t.Fatalf("unauthorized approval = %+v, %v; want %v", s, err, tc.want)
			}
		})
	}
}

type noAccessRepo struct{ t *testing.T }

func (r noAccessRepo) Transact(context.Context, func(Tx) error) error {
	r.t.Fatal("unauthorized call accessed the repository")
	return errRepo
}

func TestApproveGuardsExactIdentityAndRevision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ApprovalGuard)
		want   error
	}{
		{"other node with the same revision", func(g *ApprovalGuard) { g.Identity.NodeID = nodeB }, ErrScopeDenied},
		{"other fingerprint", func(g *ApprovalGuard) { g.Identity.Fingerprint = "fingerprint-b" }, ErrStaleRevision},
		{"other incarnation", func(g *ApprovalGuard) { g.Identity.Incarnation = incB }, ErrStaleRevision},
		{"other generation", func(g *ApprovalGuard) { g.Identity.Generation = "8" }, ErrStaleRevision},
		{"missing generation", func(g *ApprovalGuard) { g.Identity.Generation = "" }, ErrStaleRevision},
		{"other revision", func(g *ApprovalGuard) { g.Revision++ }, ErrStaleRevision},
		{"missing revision", func(g *ApprovalGuard) { g.Revision = 0 }, ErrStaleRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, guard, auth := pending(t)
			before := repo.nodes[nodeA]
			tc.change(&guard)
			s, err := svc.Approve(context.Background(), nodeA, guard, auth)
			if err != tc.want || s != (State{}) || repo.nodes[nodeA] != before {
				t.Fatalf("guarded approval = %+v, %v; want %v and no mutation", s, err, tc.want)
			}
		})
	}
}

func TestApproveRejectsRotatedOrRevokedPendingBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*NodeRecord)
	}{
		{"revoked", func(n *NodeRecord) { n.Active = false }},
		{"rotated", func(n *NodeRecord) { n.Current.Fingerprint = "fingerprint-b"; n.Current.Generation = "8" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, guard, auth := pending(t)
			before := repo.nodes[nodeA]
			tc.change(&before)
			repo.nodes[nodeA] = before
			// Neither an old review nor a review of the replacement binding can
			// approve the disconnected CSR identity.
			for _, id := range []Identity{guard.Identity, before.Current} {
				guard.Identity = id
				s, err := svc.Approve(context.Background(), nodeA, guard, auth)
				if err != ErrConflict || s != (State{}) || repo.nodes[nodeA] != before {
					t.Fatalf("invalidated approval = %+v, %v", s, err)
				}
			}
		})
	}
}
