package neutralpeer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
)

func TestResolveRechecksCurrentOwnerAndReturnsZeroEvidenceOnDenial(t *testing.T) {
	c := newCertificates(t)
	leaf, replacement := c.issue(t, 2)[0], c.issue(t, 3)[0]
	id, rotated := identity(leaf, nodeA), identity(replacement, nodeA)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		alter  func(*enrollment.NodeRecord)
		remove bool
		want   error
	}{
		{name: "missing owner", remove: true, want: enrollment.ErrUnauthenticated},
		{name: "revoked", alter: func(n *enrollment.NodeRecord) { n.Active = false }, want: enrollment.ErrUnauthenticated},
		{name: "rotated fingerprint", alter: func(n *enrollment.NodeRecord) { n.Current = rotated }, want: enrollment.ErrUnauthenticated},
		{name: "foreign owner row", alter: func(n *enrollment.NodeRecord) { n.NodeID = nodeB }, want: enrollment.ErrUnauthenticated},
		{name: "foreign current node", alter: func(n *enrollment.NodeRecord) { n.Current.NodeID = nodeB }, want: enrollment.ErrUnauthenticated},
		{name: "invalid current generation", alter: func(n *enrollment.NodeRecord) { n.Current.Generation = "07" }, want: enrollment.ErrUnauthenticated},
		{name: "invalid current incarnation", alter: func(n *enrollment.NodeRecord) { n.Current.Incarnation = "" }, want: enrollment.ErrUnauthenticated},
		{name: "assigned", alter: func(n *enrollment.NodeRecord) { n.Status = "ASSIGNED" }, want: enrollment.ErrScopeDenied},
		{name: "unknown scope", alter: func(n *enrollment.NodeRecord) { n.Status = "" }, want: enrollment.ErrScopeDenied},
		{name: "generation advanced", alter: func(n *enrollment.NodeRecord) { n.Current.Generation = "8" }, want: enrollment.ErrStaleRevision},
		{name: "incarnation changed", alter: func(n *enrollment.NodeRecord) { n.Current.Incarnation = incB }, want: enrollment.ErrStaleRevision},
		{name: "revoked and assigned", alter: func(n *enrollment.NodeRecord) { n.Active = false; n.Status = "ASSIGNED" }, want: enrollment.ErrUnauthenticated},
		{name: "assigned and stale", alter: func(n *enrollment.NodeRecord) { n.Status = "ASSIGNED"; n.Current.Generation = "8" }, want: enrollment.ErrScopeDenied},
		{name: "unassigned stays neutral", alter: func(n *enrollment.NodeRecord) { n.Status = enrollment.Unassigned; n.Revision++ }},
		{name: "only current matters", alter: func(n *enrollment.NodeRecord) { n.Enrolled = rotated }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepository(id)
			resolve, err := New(repo, []enrollment.Identity{id})
			if resolve == nil || err != nil {
				t.Fatal("valid binding rejected")
			}
			wantPeer := enrollment.PeerEvidence{VerifiedMTLS: true, Identity: id}
			if got, err := resolve(ctx, leaf); got != wantPeer || err != nil {
				t.Fatal("initial current binding must succeed")
			}
			if tc.remove {
				delete(repo.nodes, nodeA)
			} else {
				repo.update(nodeA, tc.alter)
			}
			if tc.want != nil {
				wantPeer = enrollment.PeerEvidence{}
			}
			got, err := resolve(ctx, leaf)
			if err != tc.want || got != wantPeer || repo.transactions != 2 || repo.reads != 2 || repo.lastNode != nodeA {
				t.Fatalf("expected a fresh owner read with exact evidence policy and result %v", tc.want)
			}
		})
	}
}

func (r *repository) update(node string, alter func(*enrollment.NodeRecord)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.nodes[node]
	alter(&n)
	r.nodes[node] = n
}

func TestHeartbeatRevocationDuringBodyAndOnNextRequest(t *testing.T) {
	c := newCertificates(t)
	chainA, chainB := c.issue(t, 2), c.issue(t, 3)
	a, b := identity(chainA[0], nodeA), identity(chainB[0], nodeB)
	repo := newRepository(a, b)
	resolve, err := New(repo, []enrollment.Identity{a, b})
	if resolve == nil || err != nil {
		t.Fatal("valid bindings rejected")
	}
	h := heartbeat.New(enrollment.New(repo, nil), resolve)

	first := report(nodeA, chainA)
	first.Body = &readSpy{ReadCloser: first.Body, before: func() {
		repo.update(nodeA, func(n *enrollment.NodeRecord) { n.Active = false })
	}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, first)
	assertHTTPDenial(t, w, http.StatusUnauthorized, "UNAUTHENTICATED")
	if repo.transactions != 2 || repo.reads != 2 {
		t.Fatal("revocation during body read must be caught by the final owner check")
	}

	next := report(nodeA, chainA)
	spy := &readSpy{ReadCloser: next.Body, before: func() { t.Error("revoked credential reached body read") }}
	next.Body = spy
	w = httptest.NewRecorder()
	h.ServeHTTP(w, next)
	assertHTTPDenial(t, w, http.StatusUnauthorized, "UNAUTHENTICATED")
	if spy.reads != 0 || repo.transactions != 3 || repo.reads != 3 {
		t.Fatal("next report must use the current owner before any body read")
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, report(nodeB, chainB))
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 || repo.transactions != 5 || repo.reads != 5 {
		t.Fatal("revocation of one credential must not change another peer's authorization")
	}
}

func assertHTTPDenial(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var response struct{ Code string }
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != status || response.Code != code ||
		strings.Contains(w.Body.String(), nodeA) || strings.Contains(w.Body.String(), nodeB) {
		t.Fatalf("expected redacted heartbeat denial %d %s", status, code)
	}
}
