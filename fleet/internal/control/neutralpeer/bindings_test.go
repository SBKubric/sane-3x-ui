package neutralpeer

import (
	"context"
	"crypto/x509"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

func TestNewRejectsInvalidOrNonUniqueBindings(t *testing.T) {
	c := newCertificates(t)
	a, b := identity(c.issue(t, 2)[0], nodeA), identity(c.issue(t, 3)[0], nodeB)
	modified := func(change func(*enrollment.Identity)) []enrollment.Identity {
		id := a
		change(&id)
		return []enrollment.Identity{id}
	}
	repo := newRepository(a)
	duplicateNode, duplicateFingerprint := b, b
	duplicateNode.NodeID, duplicateFingerprint.Fingerprint = a.NodeID, a.Fingerprint
	for _, tc := range []struct {
		name string
		repo enrollment.Repository
		ids  []enrollment.Identity
	}{
		{"no repository", nil, []enrollment.Identity{a}},
		{"typed nil repository", (*repository)(nil), []enrollment.Identity{a}},
		{"empty bindings", repo, nil},
		{"noncanonical node", repo, modified(func(i *enrollment.Identity) { i.NodeID = strings.ToUpper(i.NodeID) })},
		{"missing node", repo, modified(func(i *enrollment.Identity) { i.NodeID = "" })},
		{"wrong UUID variant", repo, modified(func(i *enrollment.Identity) { i.NodeID = strings.Replace(i.NodeID, "-8000-", "-7000-", 1) })},
		{"wrong UUID version", repo, modified(func(i *enrollment.Identity) { i.Incarnation = strings.Replace(i.Incarnation, "-4000-", "-9000-", 1) })},
		{"missing incarnation", repo, modified(func(i *enrollment.Identity) { i.Incarnation = "" })},
		{"missing fingerprint", repo, modified(func(i *enrollment.Identity) { i.Fingerprint = "" })},
		{"mixed case fingerprint", repo, modified(func(i *enrollment.Identity) { i.Fingerprint = "A" + i.Fingerprint[1:] })},
		{"non-hex fingerprint", repo, modified(func(i *enrollment.Identity) { i.Fingerprint = "z" + i.Fingerprint[1:] })},
		{"short fingerprint", repo, modified(func(i *enrollment.Identity) { i.Fingerprint = i.Fingerprint[1:] })},
		{"empty generation", repo, modified(func(i *enrollment.Identity) { i.Generation = "" })},
		{"leading zero generation", repo, modified(func(i *enrollment.Identity) { i.Generation = "07" })},
		{"negative generation", repo, modified(func(i *enrollment.Identity) { i.Generation = "-1" })},
		{"surrounded by whitespace", repo, modified(func(i *enrollment.Identity) { i.Generation = "7\n" })},
		{"node reused for another fingerprint", repo, []enrollment.Identity{a, duplicateNode}},
		{"fingerprint reused for another node", repo, []enrollment.Identity{a, duplicateFingerprint}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolve, err := New(tc.repo, tc.ids)
			if resolve != nil || err == nil || repo.transactions != 0 {
				t.Fatal("invalid construction must fail without using storage or returning a resolver")
			}
		})
	}
}

func TestSnapshotIsIndependentAndUsesOnlyExactLeafDER(t *testing.T) {
	c := newCertificates(t)
	leafA, leafB, unknown := c.issue(t, 2)[0], c.issue(t, 3)[0], c.issue(t, 4)[0]
	a, b := identity(leafA, nodeA), identity(leafB, nodeB)
	a.Generation = "0"
	b.Generation = "18446744073709551616" // C0 decimal is not capped at uint64.
	repo := newRepository(a, b)
	ids := []enrollment.Identity{a, b}
	resolve, err := New(repo, ids)
	if resolve == nil || err != nil {
		t.Fatal("valid canonical bindings rejected")
	}
	ids[0], ids[1] = identity(unknown, nodeA), enrollment.Identity{}
	for _, tc := range []struct {
		leaf *x509.Certificate
		id   enrollment.Identity
	}{{leafA, a}, {leafB, b}} {
		peer, err := resolve(context.Background(), tc.leaf)
		if err != nil || peer != (enrollment.PeerEvidence{VerifiedMTLS: true, Identity: tc.id}) {
			t.Fatal("must return the original credential identity and only neutral evidence")
		}
	}
	if leafA.Subject.String() != unknown.Subject.String() {
		t.Fatal("fixture subjects should match")
	}
	for _, leaf := range []*x509.Certificate{nil, {}, unknown} {
		peer, err := resolve(context.Background(), leaf)
		if err != enrollment.ErrUnauthenticated || peer != (enrollment.PeerEvidence{}) || repo.transactions != 2 {
			t.Fatal("missing or unknown DER must not authenticate or consult owner storage")
		}
	}
}
