//go:build fleet_neutral_handoff

package neutralhandoff_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/neutralserver"
)

const (
	requestTimeout  = 5 * time.Second
	shutdownTimeout = 6 * time.Second
	leafSubject     = "synthetic neutral handoff client"
)

type fixture struct {
	repo                                                                  *memoryRepository
	service                                                               *enrollment.Service
	identity                                                              enrollment.Identity
	pending                                                               enrollment.State
	serverTLS, agentTLS, foreignTLS, unregisteredTLS, rogueTLS, noCertTLS *tls.Config
	resolve                                                               heartbeat.ResolvePeer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	now := time.Now()
	serverCA := testCA(t, now, "handoff synthetic server CA")
	clientCA := testCA(t, now, "handoff synthetic client CA")
	rogueCA := testCA(t, now, "handoff synthetic untrusted CA")

	server := serverCA.leaf(t, now, 2, "handoff synthetic loopback server", x509.ExtKeyUsageServerAuth)
	agent := clientCA.leaf(t, now, 2, leafSubject, x509.ExtKeyUsageClientAuth)
	unregistered := clientCA.leaf(t, now, 3, leafSubject, x509.ExtKeyUsageClientAuth)
	foreign := clientCA.leaf(t, now, 4, leafSubject, x509.ExtKeyUsageClientAuth)
	rogue := rogueCA.leaf(t, now, 2, leafSubject, x509.ExtKeyUsageClientAuth)
	serverTLS, err := neutralserver.ServerTLS(server, clientCA.pool())
	if err != nil {
		t.Fatalf("server TLS config: %v", err)
	}

	clientTLS := func() *tls.Config {
		return &tls.Config{RootCAs: serverCA.pool(), MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13}
	}
	agentTLS, foreignTLS, unregisteredTLS, rogueTLS, noCertTLS := clientTLS(), clientTLS(), clientTLS(), clientTLS(), clientTLS()
	agentTLS.Certificates = []tls.Certificate{agent}
	foreignTLS.Certificates = []tls.Certificate{foreign}
	unregisteredTLS.Certificates = []tls.Certificate{unregistered}
	// Force presentation of the untrusted leaf instead of allowing the Go
	// client to omit it based on the server's advertised trusted CA names.
	// Server-side verification and the client's server verification stay on.
	rogueTLS.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &rogue, nil }

	repo := &memoryRepository{data: memoryTx{
		invites: map[string]enrollment.Invite{},
		nodes:   map[string]enrollment.NodeRecord{},
	}}
	service := enrollment.New(repo, func() time.Time { return now })
	registeredLeaf := sha256.Sum256(agent.Leaf.Raw)
	foreignLeaf := sha256.Sum256(foreign.Leaf.Raw)
	identity := enrollment.Identity{NodeID: nodeID, Fingerprint: fmt.Sprintf("%x", registeredLeaf), Incarnation: incarnation, Generation: "7"}
	foreignIdentity := enrollment.Identity{NodeID: foreignNodeID, Fingerprint: fmt.Sprintf("%x", foreignLeaf), Incarnation: foreignIncarnation, Generation: "3"}
	state := enrollFixture(t, service, repo, now, "a", identity)
	enrollFixture(t, service, repo, now, "b", foreignIdentity)

	// The registry is built only by the fixture owner, before serving. It is
	// immutable and never looks up an identity by subject, request, or node.
	bindings := map[[sha256.Size]byte]enrollment.Identity{registeredLeaf: identity, foreignLeaf: foreignIdentity}
	resolve := func(ctx context.Context, leaf *x509.Certificate) (enrollment.PeerEvidence, error) {
		if leaf == nil {
			return enrollment.PeerEvidence{}, enrollment.ErrUnauthenticated
		}
		bound, registered := bindings[sha256.Sum256(leaf.Raw)]
		if !registered {
			return enrollment.PeerEvidence{}, enrollment.ErrUnauthenticated
		}
		err := repo.Transact(ctx, func(tx enrollment.Tx) error {
			n, found, err := tx.Node(bound.NodeID)
			switch {
			case err != nil:
				return enrollment.ErrUnavailable
			case !found || !n.Active || n.NodeID != bound.NodeID || n.Current.NodeID != bound.NodeID || n.Current.Fingerprint != bound.Fingerprint:
				return enrollment.ErrUnauthenticated
			case n.Status != enrollment.PendingApproval && n.Status != enrollment.Unassigned:
				return enrollment.ErrScopeDenied
			case n.Current != bound:
				return enrollment.ErrStaleRevision
			default:
				return nil
			}
		})
		if err != nil {
			switch err {
			case enrollment.ErrUnauthenticated, enrollment.ErrScopeDenied, enrollment.ErrStaleRevision:
				return enrollment.PeerEvidence{}, err
			default:
				return enrollment.PeerEvidence{}, enrollment.ErrUnavailable
			}
		}
		return enrollment.PeerEvidence{VerifiedMTLS: true, Identity: bound}, nil
	}
	f := &fixture{repo: repo, service: service, identity: identity, pending: state, serverTLS: serverTLS,
		agentTLS: agentTLS, foreignTLS: foreignTLS, unregisteredTLS: unregisteredTLS, rogueTLS: rogueTLS, noCertTLS: noCertTLS, resolve: resolve}
	f.assertPending(t)
	return f
}

func enrollFixture(t *testing.T, service *enrollment.Service, repo *memoryRepository, now time.Time, label string, identity enrollment.Identity) enrollment.State {
	t.Helper()
	inviteID, attempt := "fixture-invite-"+label, "fixture-attempt-"+label
	repo.data.invites[inviteID] = enrollment.Invite{NodeID: identity.NodeID, ExpiresAt: now.Add(time.Minute)}
	// Only the bootstrap proofs are fixture inputs. The real Enroll call
	// consumes the invitation and establishes the authoritative record.
	state, err := service.Enroll(t.Context(), identity.NodeID, enrollment.EnrollmentEvidence{
		TLS:   enrollment.TLSEvidence{Attempt: attempt, VerifiedServer: true},
		CSR:   enrollment.CSREvidence{Attempt: attempt, Verified: true, Identity: identity},
		Proof: enrollment.InviteEvidence{Attempt: attempt, InviteID: inviteID, Verified: true},
	})
	if err != nil || state != (enrollment.State{NodeID: identity.NodeID, Status: enrollment.PendingApproval, Revision: 1}) {
		t.Fatalf("real enrollment did not establish pending state: state=%+v err=%v", state, err)
	}
	if !repo.data.invites[inviteID].Consumed {
		t.Fatal("real enrollment did not consume the fixture invitation")
	}
	return state
}

func (f *fixture) record(t *testing.T) enrollment.NodeRecord {
	t.Helper()
	var n enrollment.NodeRecord
	err := f.repo.Transact(t.Context(), func(tx enrollment.Tx) error {
		var found bool
		var err error
		n, found, err = tx.Node(nodeID)
		if !found && err == nil {
			return errors.New("fixture node missing")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *fixture) assertPending(t *testing.T) {
	t.Helper()
	want := enrollment.NodeRecord{State: f.pending, Active: true, Enrolled: f.identity, Current: f.identity}
	if f.record(t) != want {
		t.Fatal("pending enrollment or credential changed")
	}
}

func (f *fixture) change(t *testing.T, edit func(*enrollment.NodeRecord)) {
	t.Helper()
	if err := f.repo.change(nodeID, edit); err != nil {
		t.Fatal(err)
	}
}

type memoryRepository struct {
	mu   sync.Mutex
	data memoryTx
}

type memoryTx struct {
	invites map[string]enrollment.Invite
	nodes   map[string]enrollment.NodeRecord
}

func (r *memoryRepository) Transact(ctx context.Context, fn func(enrollment.Tx) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := memoryTx{invites: maps.Clone(r.data.invites), nodes: maps.Clone(r.data.nodes)}
	if err := fn(tx); err != nil {
		return err
	}
	r.data = tx
	return nil
}

func (r *memoryRepository) change(node string, edit func(*enrollment.NodeRecord)) error {
	return r.Transact(context.Background(), func(tx enrollment.Tx) error {
		n, found, err := tx.Node(node)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("fixture node missing")
		}
		edit(&n)
		return tx.PutNode(n)
	})
}

func (tx memoryTx) Invite(id string) (enrollment.Invite, bool, error) {
	i, found := tx.invites[id]
	return i, found, nil
}

func (tx memoryTx) Node(id string) (enrollment.NodeRecord, bool, error) {
	n, found := tx.nodes[id]
	return n, found, nil
}

func (tx memoryTx) ConsumeInvite(id string) error {
	i, found := tx.invites[id]
	if !found || i.Consumed || i.Revoked {
		return errors.New("fixture invitation unavailable")
	}
	i.Consumed = true
	tx.invites[id] = i
	return nil
}

func (tx memoryTx) PutNode(n enrollment.NodeRecord) error {
	tx.nodes[n.NodeID] = n
	return nil
}

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func testCA(t *testing.T, now time.Time, name string) authority {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true, IsCA: true,
		KeyUsage: x509.KeyUsageCertSign}
	return authority{cert: sign(t, tmpl, tmpl, &key.PublicKey, key), key: key}
}

func (a authority) leaf(t *testing.T, now time.Time, serial int64, name string, use x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Minute * 15),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{use}}
	if use == x509.ExtKeyUsageServerAuth {
		tmpl.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
	}
	leaf := sign(t, tmpl, a.cert, &key.PublicKey, a.key)
	return tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key, Leaf: leaf}
}

func (a authority) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(a.cert)
	return p
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func sign(t *testing.T, tmpl, parent *x509.Certificate, pub *ecdsa.PublicKey, key *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

type loopback struct {
	addr, origin                  string
	requests, resolved, bodyReads atomic.Int32
}

// The middleware only observes boundaries and can flip fixture authority at
// the first handler read. The real heartbeat owns all request/response logic.
func (f *fixture) serve(t *testing.T, onFirstRead func() error) *loopback {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	s := &loopback{addr: addr, origin: "https://" + addr}
	h := heartbeat.New(f.service, func(ctx context.Context, leaf *x509.Certificate) (enrollment.PeerEvidence, error) {
		peer, err := f.resolve(ctx, leaf)
		if err == nil {
			s.resolved.Add(1)
		}
		return peer, err
	})
	observer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		r.Body = &observedBody{ReadCloser: r.Body, first: func() error {
			s.bodyReads.Add(1)
			if onFirstRead != nil {
				return onFirstRead()
			}
			return nil
		}}
		h.ServeHTTP(w, r)
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- neutralserver.Serve(ctx, ln, f.serverTLS, observer) }()
	t.Cleanup(func() {
		defer ln.Close()
		cancel()
		timer := time.NewTimer(shutdownTimeout)
		defer timer.Stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("orderly server cancellation returned error: %v", err)
			}
		case <-timer.C:
			t.Error("neutral server did not stop within the cleanup bound")
		}
		conn, err := net.DialTimeout("tcp4", addr, time.Second)
		if err == nil {
			conn.Close()
			t.Error("neutral listener still accepted a connection after shutdown")
		}
	})
	return s
}

type observedBody struct {
	io.ReadCloser
	first func() error
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n != 0 && b.first != nil {
		onFirstRead := b.first
		b.first = nil
		if hookErr := onFirstRead(); hookErr != nil {
			return 0, hookErr
		}
	}
	return n, err
}

type wireClient struct {
	origin string
	client *http.Client
}

type wireResponse struct {
	status int
	cache  string
	body   []byte
}

func (s *loopback) client(t *testing.T, cfg *tls.Config) *wireClient {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: cfg.Clone(), TLSHandshakeTimeout: requestTimeout}
	t.Cleanup(transport.CloseIdleConnections)
	return &wireClient{origin: s.origin, client: &http.Client{Transport: transport, Timeout: requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (c *wireClient) do(t *testing.T, body string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.origin+"/agent/v1/heartbeat", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = nil // Do not replay a probe from a reused connection.
	req.Header.Set("Content-Type", "application/json")
	return c.client.Do(req)
}

func (c *wireClient) report(t *testing.T, body string) wireResponse {
	t.Helper()
	resp, err := c.do(t, body)
	if err != nil {
		t.Fatalf("report must get an HTTP response over verified TLS: %v", err)
	}
	defer resp.Body.Close()
	if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 || len(resp.TLS.VerifiedChains) == 0 {
		t.Fatal("control used an unverified server or non-TLS-1.3 connection")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(data) > 4096 {
		t.Fatalf("cannot read bounded heartbeat response: %v", err)
	}
	return wireResponse{status: resp.StatusCode, cache: resp.Header.Get("Cache-Control"), body: data}
}

func requestContext(t *testing.T) (context.Context, context.CancelFunc) {
	return context.WithTimeout(t.Context(), requestTimeout)
}
