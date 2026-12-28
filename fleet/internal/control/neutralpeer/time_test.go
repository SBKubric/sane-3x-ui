package neutralpeer

import (
	"context"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

func TestResolveRejectsPreviouslyVerifiedLeafOutsideCurrentValidity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shift time.Duration
	}{
		{"expired", -10 * time.Minute},
		{"not yet valid", 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCertificates(t)
			c.now = c.now.Add(tc.shift)
			leaf := c.issue(t, 2)[0] // Verified during its own, different time window.
			id := identity(leaf, nodeA)
			repo := newRepository(id)
			resolve, err := New(repo, []enrollment.Identity{id})
			if resolve == nil || err != nil {
				t.Fatal("valid binding syntax rejected")
			}
			got, err := resolve(context.Background(), leaf)
			if err != enrollment.ErrUnauthenticated || got != (enrollment.PeerEvidence{}) || repo.transactions != 0 {
				t.Fatal("outside certificate validity: expected no evidence or owner access")
			}
		})
	}
}

func TestResolveCertificateTimeBounds(t *testing.T) {
	c := newCertificates(t)
	leaf := c.issue(t, 2)[0]
	id := identity(leaf, nodeA)
	for _, tc := range []struct {
		name   string
		now    time.Time
		mutate func(*time.Time, *time.Time)
		valid  bool
	}{
		{name: "immediately before activation", now: leaf.NotBefore.Add(-time.Nanosecond)},
		{name: "exact activation", now: leaf.NotBefore, valid: true},
		{name: "immediately before expiry", now: leaf.NotAfter.Add(-time.Nanosecond), valid: true},
		{name: "exact expiry", now: leaf.NotAfter},
		{name: "immediately after expiry", now: leaf.NotAfter.Add(time.Nanosecond)},
		{name: "zero clock"},
		{name: "missing start", now: c.now, mutate: func(start, _ *time.Time) { *start = time.Time{} }},
		{name: "missing end", now: c.now, mutate: func(_, end *time.Time) { *end = time.Time{} }},
		{name: "inverted interval", now: c.now, mutate: func(start, end *time.Time) { *start, *end = *end, *start }},
		{name: "empty interval", now: leaf.NotBefore, mutate: func(start, end *time.Time) { *end = *start }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := *leaf
			if tc.mutate != nil {
				tc.mutate(&candidate.NotBefore, &candidate.NotAfter)
			}
			repo := newRepository(id)
			resolve, err := newResolver(repo, []enrollment.Identity{id}, func() time.Time { return tc.now })
			if resolve == nil || err != nil {
				t.Fatal("valid configuration rejected")
			}
			got, err := resolve(context.Background(), &candidate)
			if tc.valid {
				if got != (enrollment.PeerEvidence{VerifiedMTLS: true, Identity: id}) || err != nil || repo.transactions != 1 {
					t.Fatal("valid certificate must authenticate with one owner transaction")
				}
			} else if err != enrollment.ErrUnauthenticated || got != (enrollment.PeerEvidence{}) || repo.transactions != 0 {
				t.Fatal("invalid certificate time must fail closed before using owner storage")
			}
		})
	}
}

func TestResolveRechecksValidityAfterOwnerTransaction(t *testing.T) {
	leaf := newCertificates(t).issue(t, 2)[0]
	id := identity(leaf, nodeA)
	for _, status := range []enrollment.Status{enrollment.PendingApproval, "ASSIGNED"} {
		t.Run(string(status), func(t *testing.T) {
			now := leaf.NotAfter.Add(-time.Nanosecond)
			repo := newRepository(id)
			repo.update(nodeA, func(n *enrollment.NodeRecord) { n.Status = status })
			resolve, err := newResolver(repositoryFunc(func(ctx context.Context, apply func(enrollment.Tx) error) error {
				err := repo.Transact(ctx, apply)
				now = leaf.NotAfter // A storage wait can outlast the remaining validity.
				return err
			}), []enrollment.Identity{id}, func() time.Time { return now })
			if resolve == nil || err != nil {
				t.Fatal("valid configuration rejected")
			}
			got, err := resolve(context.Background(), leaf)
			if err != enrollment.ErrUnauthenticated || got != (enrollment.PeerEvidence{}) || repo.reads != 1 {
				t.Fatal("at expiry after storage wait, resolver must neither authenticate nor disclose scope")
			}
		})
	}
}
