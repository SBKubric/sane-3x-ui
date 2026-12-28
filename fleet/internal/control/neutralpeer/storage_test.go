package neutralpeer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
)

type repositoryFunc func(context.Context, func(enrollment.Tx) error) error

func (r repositoryFunc) Transact(ctx context.Context, apply func(enrollment.Tx) error) error {
	return r(ctx, apply)
}

type failedNodeRead struct{ ownerTx }

func (failedNodeRead) Node(string) (enrollment.NodeRecord, bool, error) {
	return enrollment.NodeRecord{}, false, enrollment.ErrStaleRevision // A storage error is not an owner decision.
}

func TestResolveFailsClosedOnStorageFailure(t *testing.T) {
	leaf := newCertificates(t).issue(t, 2)[0]
	id := identity(leaf, nodeA)
	for _, tc := range []struct {
		name  string
		alter func(r *repository, ctx context.Context, apply func(enrollment.Tx) error) error
		reads int
	}{
		{"begin", func(_ *repository, _ context.Context, _ func(enrollment.Tx) error) error {
			return enrollment.ErrUnauthenticated
		}, 0},
		{"no callback", func(_ *repository, _ context.Context, _ func(enrollment.Tx) error) error { return nil }, 0},
		{"missing transaction", func(_ *repository, _ context.Context, apply func(enrollment.Tx) error) error { return apply(nil) }, 0},
		{"read", func(_ *repository, _ context.Context, apply func(enrollment.Tx) error) error {
			return apply(failedNodeRead{})
		}, 0},
		{"ambiguous commit", func(r *repository, ctx context.Context, apply func(enrollment.Tx) error) error {
			if err := r.Transact(ctx, apply); err != nil {
				return err
			}
			return fmt.Errorf("synthetic commit diagnostic: %w", enrollment.ErrStaleRevision)
		}, 1},
		{"commit returns policy error", func(r *repository, ctx context.Context, apply func(enrollment.Tx) error) error {
			if err := r.Transact(ctx, apply); err != nil {
				return err
			}
			return enrollment.ErrScopeDenied
		}, 1},
		{"wrapped denial", func(r *repository, ctx context.Context, apply func(enrollment.Tx) error) error {
			r.update(nodeA, func(n *enrollment.NodeRecord) { n.Active = false })
			return fmt.Errorf("synthetic rollback diagnostic: %w", r.Transact(ctx, apply))
		}, 1},
		{"discarded denial", func(r *repository, ctx context.Context, apply func(enrollment.Tx) error) error {
			r.update(nodeA, func(n *enrollment.NodeRecord) { n.Active = false })
			_ = r.Transact(ctx, apply)
			return nil
		}, 1},
		{"repeated callback", func(r *repository, ctx context.Context, apply func(enrollment.Tx) error) error {
			_ = r.Transact(ctx, apply)
			return r.Transact(ctx, apply)
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRepository(id)
			resolve, err := New(repositoryFunc(func(ctx context.Context, apply func(enrollment.Tx) error) error {
				return tc.alter(fixture, ctx, apply)
			}), []enrollment.Identity{id})
			if resolve == nil || err != nil {
				t.Fatal("valid configuration rejected")
			}
			peer, err := resolve(context.Background(), leaf)
			if err != enrollment.ErrUnavailable || peer != (enrollment.PeerEvidence{}) || fixture.reads != tc.reads {
				t.Fatal("storage failure must yield only the fixed unavailable error and zero evidence")
			}
		})
	}
}

func TestResolveDoesNotAcceptCanceledRequest(t *testing.T) {
	leaf := newCertificates(t).issue(t, 2)[0]
	id := identity(leaf, nodeA)
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("pre-canceled=%t", before), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			repo := newRepository(id)
			resolve, err := New(repositoryFunc(func(got context.Context, apply func(enrollment.Tx) error) error {
				if got != ctx {
					t.Fatal("owner storage did not receive request context")
				}
				err := repo.Transact(got, apply)
				cancel()
				return err
			}), []enrollment.Identity{id})
			if resolve == nil || err != nil {
				t.Fatal("valid configuration rejected")
			}
			wantReads := 1
			if before {
				cancel()
				wantReads = 0
			}
			peer, err := resolve(ctx, leaf)
			if err != enrollment.ErrUnavailable || peer != (enrollment.PeerEvidence{}) || repo.reads != wantReads {
				t.Fatal("canceled request must not return evidence")
			}
		})
	}
}

func TestHeartbeatDoesNotReadBodyOnAmbiguousOwnerCommit(t *testing.T) {
	chain := newCertificates(t).issue(t, 2)
	id := identity(chain[0], nodeA)
	repo := newRepository(id)
	const diagnostic = "private synthetic storage diagnostic"
	resolve, err := New(repositoryFunc(func(ctx context.Context, apply func(enrollment.Tx) error) error {
		if err := repo.Transact(ctx, apply); err != nil {
			return err
		}
		return errors.New(diagnostic)
	}), []enrollment.Identity{id})
	if resolve == nil || err != nil {
		t.Fatal("valid configuration rejected")
	}
	req := report(nodeA, chain)
	spy := &readSpy{ReadCloser: req.Body, before: func() { t.Error("body read despite ambiguous owner commit") }}
	req.Body = spy
	w := httptest.NewRecorder()
	heartbeat.New(enrollment.New(repo, nil), resolve).ServeHTTP(w, req)
	assertHTTPDenial(t, w, http.StatusServiceUnavailable, "UNAVAILABLE")
	if spy.reads != 0 || repo.transactions != 1 || repo.reads != 1 || strings.Contains(w.Body.String(), diagnostic) ||
		strings.Contains(w.Body.String(), id.Fingerprint) {
		t.Fatal("storage failure exposed peer or internal details, or allowed a body read")
	}
}
