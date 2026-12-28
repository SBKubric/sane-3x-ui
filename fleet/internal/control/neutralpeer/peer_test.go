package neutralpeer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
)

const (
	nodeA = "d0000000-0000-4000-8000-000000000003"
	nodeB = "d0000000-0000-4000-8000-000000000005"
	incA  = "d0000000-0000-4000-8000-000000000004"
	incB  = "d0000000-0000-4000-8000-000000000006"
)

func TestHeartbeatChecksOwnerBeforeReadingAndRechecksAfter(t *testing.T) {
	chain := newCertificates(t).issue(t, 2)
	id := identity(chain[0], nodeA)
	repo := newRepository(id)
	resolve, err := New(repo, []enrollment.Identity{id})
	if err != nil || resolve == nil || repo.transactions != 0 {
		t.Fatal("construction must succeed without consulting owner storage")
	}
	h := heartbeat.New(enrollment.New(repo, nil), resolve)
	req := report(nodeA, chain)
	req.Body = &readSpy{ReadCloser: req.Body, before: func() {
		if repo.transactions != 1 || repo.reads != 1 || repo.lastNode != nodeA {
			t.Fatal("body read before committed owner verification")
		}
	}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 || repo.transactions != 2 || repo.reads != 2 {
		t.Fatal("expected an empty acceptance only after the independent owner recheck")
	}
}

type repository struct {
	mu                  sync.Mutex
	nodes               map[string]enrollment.NodeRecord
	transactions, reads int
	lastNode            string
}

func newRepository(ids ...enrollment.Identity) *repository {
	r := &repository{nodes: make(map[string]enrollment.NodeRecord, len(ids))}
	for _, id := range ids {
		r.nodes[id.NodeID] = enrollment.NodeRecord{
			State:    enrollment.State{NodeID: id.NodeID, Status: enrollment.PendingApproval, Revision: 1},
			Enrolled: id, Current: id, Active: true,
		}
	}
	return r
}

func (r *repository) Transact(_ context.Context, apply func(enrollment.Tx) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transactions++
	return apply(ownerTx{r})
}

type ownerTx struct{ r *repository }

func (tx ownerTx) Node(id string) (enrollment.NodeRecord, bool, error) {
	tx.r.reads++
	tx.r.lastNode = id
	n, ok := tx.r.nodes[id]
	return n, ok, nil
}

func (ownerTx) Invite(string) (enrollment.Invite, bool, error) { panic("unexpected invite read") }
func (ownerTx) ConsumeInvite(string) error                     { panic("unexpected invite write") }
func (ownerTx) PutNode(enrollment.NodeRecord) error            { panic("unexpected node write") }

type certificates struct {
	now   time.Time
	ca    *x509.Certificate
	key   ed25519.PrivateKey
	roots *x509.CertPool
}

func newCertificates(t *testing.T) certificates {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	pub, key := newKey(t)
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "synthetic peer CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	ca = signCertificate(t, ca, ca, pub, key)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return certificates{now: now, ca: ca, key: key, roots: roots}
}

func (c certificates) issue(t *testing.T, serial int64) []*x509.Certificate {
	t.Helper()
	pub, _ := newKey(t)
	leaf := signCertificate(t, &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "same synthetic peer"},
		NotBefore: c.now.Add(-time.Minute), NotAfter: c.now.Add(time.Minute),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, c.ca, pub, c.key)
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots: c.roots, CurrentTime: c.now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil || len(chains) != 1 {
		t.Fatal("fixture certificate verification failed")
	}
	return chains[0]
}

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal("fixture key generation failed")
	}
	return pub, key
}

func signCertificate(t *testing.T, template, parent *x509.Certificate, pub ed25519.PublicKey, key ed25519.PrivateKey) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, template, parent, pub, key)
	if err != nil {
		t.Fatal("fixture certificate signing failed")
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal("fixture certificate parsing failed")
	}
	return cert
}

func identity(leaf *x509.Certificate, node string) enrollment.Identity {
	sum := sha256.Sum256(leaf.Raw)
	return enrollment.Identity{NodeID: node, Fingerprint: hex.EncodeToString(sum[:]), Incarnation: incA, Generation: "7"}
}

func report(node string, chain []*x509.Certificate) *http.Request {
	wire := `{"nodeId":"` + node + `","offer":{"capabilities":[],"protocolVersions":["1"],"protocols":[]}}`
	request := httptest.NewRequest(http.MethodPost, "/agent/v1/heartbeat", strings.NewReader(wire))
	request.Header.Set("Content-Type", "application/json")
	request.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{chain}}
	return request
}

type readSpy struct {
	io.ReadCloser
	before func()
	reads  int
}

func (s *readSpy) Read(p []byte) (int, error) {
	if s.reads == 0 {
		s.before()
	}
	s.reads++
	return s.ReadCloser.Read(p)
}
