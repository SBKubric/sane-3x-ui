package neutralpeer

import (
	"context"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

func TestConcurrentReportsDoNotShareEvidenceAcrossRevocation(t *testing.T) {
	c := newCertificates(t)
	leafA, leafB := c.issue(t, 2)[0], c.issue(t, 3)[0]
	a, b := identity(leafA, nodeA), identity(leafB, nodeB)
	repo := newRepository(a, b)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctxA, cancelA := context.WithCancel(ctx)
	defer cancelA()
	entered, release := make(chan struct{}), make(chan struct{})
	resolve, err := New(repositoryFunc(func(got context.Context, apply func(enrollment.Tx) error) error {
		if got == ctxA {
			close(entered)
			select {
			case <-release:
			case <-got.Done():
				return got.Err()
			}
		}
		return repo.Transact(got, apply)
	}), []enrollment.Identity{a, b})
	if resolve == nil || err != nil {
		t.Fatal("valid configuration rejected")
	}

	wantA := enrollment.PeerEvidence{VerifiedMTLS: true, Identity: a}
	if peer, err := resolve(ctx, leafA); peer != wantA || err != nil {
		t.Fatal("initial A binding should authenticate")
	}
	aDenied := make(chan bool, 1)
	go func() {
		peer, err := resolve(ctxA, leafA)
		aDenied <- peer == (enrollment.PeerEvidence{}) && err == enrollment.ErrUnauthenticated
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("A did not start a fresh owner transaction")
	}
	repo.update(nodeA, func(n *enrollment.NodeRecord) { n.Active = false })

	const reports = 16
	bAllowed := make(chan bool, reports)
	wantB := enrollment.PeerEvidence{VerifiedMTLS: true, Identity: b}
	for range reports {
		go func() {
			peer, err := resolve(ctx, leafB)
			bAllowed <- peer == wantB && err == nil
		}()
	}
	for range reports {
		select {
		case valid := <-bAllowed:
			if !valid {
				t.Fatal("pending resolution of revoked A affected independent B")
			}
		case <-ctx.Done():
			t.Fatal("B could not resolve while A waited for storage")
		}
	}
	close(release)
	select {
	case denied := <-aDenied:
		if !denied {
			t.Fatal("A must see the revocation after its owner wait")
		}
	case <-ctx.Done():
		t.Fatal("A did not finish its owner verification")
	}
	if repo.transactions != reports+2 || repo.reads != reports+2 {
		t.Fatal("every resolve must use its own authoritative read")
	}
}
