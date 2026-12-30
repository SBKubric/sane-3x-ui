//go:build fleet_usage_handoff

// Run only through run.sh in a disposable, socket-only PostgreSQL fixture.
package usageprobe

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	a "github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	p "github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	h "github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagehttp"
	"github.com/SBKubric/sane-3x-ui/fleet/migrations"
	u "github.com/coinman-dev/3ax-ui/v2/managed/usage"
	d "github.com/coinman-dev/3ax-ui/v2/managed/usage/delivery"
	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
)

const dsn = "host=/var/run/postgresql port=5432 dbname=fleet_owner_test user=postgres sslmode=disable connect_timeout=3"
const finite = "ce000000-0000-4000-8000-000000000001"
const unlimited = "ce000000-0000-4000-8000-000000000002"

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func id(n int) string { return fmt.Sprintf("ce000000-0000-4000-8000-%012d", n) }
func startPG(t *testing.T, ctx context.Context) *sql.DB {
	t.Helper()
	if os.Getenv("FLEET_USAGE_TEST_PG") != "yes" {
		t.Fatal("isolated PG fixture required")
	}
	db, err := sql.Open("postgres", dsn)
	require(t, err)
	t.Cleanup(func() { db.Close() })
	var ok bool
	require(t, db.QueryRowContext(ctx, `SELECT current_setting('server_version_num')='170005' AND inet_server_addr() IS NULL AND current_setting('listen_addresses')='' AND current_database()='fleet_owner_test'`).Scan(&ok))
	if !ok {
		t.Fatal("unexpected DB fixture")
	}
	return db
}
func local(t *testing.T, ctx context.Context, path string, r u.Reader) (*sql.DB, *u.Store) {
	t.Helper()
	db, err := sql.Open("sqlite3", path+"?_busy_timeout=5000&_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on")
	require(t, err)
	t.Cleanup(func() { db.Close() })
	s, err := u.Open(ctx, db)
	require(t, err)
	require(t, s.Bind(ctx, r))
	return db, s
}
func marshal(t *testing.T, b u.Batch) []byte {
	t.Helper()
	raw, err := json.Marshal(b)
	require(t, err)
	if bytes.Contains(raw, []byte("fixture-")) {
		t.Fatal("reader or source crossed wire")
	}
	return raw
}

func clientCert(t *testing.T, serial int64) tls.Certificate {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "agent"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	raw, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key, Leaf: leaf}
}

func startTLS(t *testing.T, h http.Handler, peers ...tls.Certificate) *httptest.Server {
	t.Helper()
	pool := x509.NewCertPool()
	for _, peer := range peers {
		pool.AddCert(peer.Leaf)
	}
	s := httptest.NewUnstartedServer(h)
	s.TLS = &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.Config.ReadTimeout = 5 * time.Second
	s.Config.WriteTimeout = 5 * time.Second
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func client(t *testing.T, s *httptest.Server, certs ...tls.Certificate) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: certs}}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type drop struct{ http.ResponseWriter }

func (w drop) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w drop) WriteHeader(code int) {
	if code == 200 {
		panic(http.ErrAbortHandler)
	}
	w.ResponseWriter.WriteHeader(code)
}
func TestUsageTransportJoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	pg := startPG(t, ctx)
	script, err := migrations.RegisteredBootstrapSQL()
	require(t, err)
	_, err = pg.ExecContext(ctx, script)
	require(t, err)
	store := p.New(pg)
	require(t, store.Open(ctx, finite, 9, a.Quota{Bytes: 100}, 0))
	require(t, store.OpenUnlimited(ctx, unlimited, 9, 0))
	at := time.Date(2026, 12, 24, 11, 0, 0, 123, time.UTC)
	var scopes [2]p.UsageScope
	var readers [2]u.Reader
	var paths [2]string
	var raw [2][]byte
	var grants [2]string
	for i := range 2 {
		// The issuer and binding map are provisioned before any body is received.
		issuer := a.Issuer{Chain: id(10 + i), Node: id(20 + i), Assignment: id(30 + i), Incarnation: id(40 + i), Generation: 7}
		scopes[i] = p.UsageScope{Issuer: issuer, Bindings: map[string]p.UsageBinding{"finite-alias": {Subscription: finite, Epochs: []uint64{9}}, "free-alias": {Subscription: unlimited, Epochs: []uint64{9}, UnlimitedEpochs: []uint64{9}}}}
		claim, err := store.Claim(ctx, p.ClaimScope{Issuer: issuer, Policy: a.Policy{Subscription: finite, Epoch: 9, Quota: a.Quota{Bytes: 100}, AllowClaims: true}}, a.ClaimRequest{Subscription: finite, Epoch: 9, Key: id(50 + i), Desired: 50}, at)
		require(t, err)
		g := claim.Grant
		grants[i] = g.ID
		if claim.Pending || g.Amount != 50 || g.Issuer != issuer {
			t.Fatal("missing grant")
		}
		li := u.Issuer{Chain: id(10 + i), Node: id(20 + i), Assignment: id(30 + i), Incarnation: id(40 + i), Generation: 7}
		r := u.Reader{Issuer: li, ID: "fixture-reader"}
		readers[i] = r
		paths[i] = filepath.Join(t.TempDir(), "local.sqlite")
		db, s := local(t, ctx, paths[i], r)
		b := u.Binding{Issuer: li, Subscription: finite, LocalBinding: "finite-alias", Epoch: 9, Mode: u.Finite, Grant: &u.Grant{ID: g.ID, Subscription: finite, Issuer: li, Epoch: 9, Amount: g.Amount, NotBefore: g.NotBefore, NotAfter: g.NotAfter}}
		delta := u.Delta{SourceID: "fixture-one", Subscription: finite, LocalBinding: "finite-alias", GrantID: g.ID, Epoch: 9, Up: 7, Down: 3, ObservedAt: at.Add(time.Second)}
		seq, err := s.Append(ctx, r, delta, b)
		require(t, err)
		if seq != 1 {
			t.Fatal(seq)
		}
		seq, err = s.Append(ctx, r, u.Delta{SourceID: "fixture-two", Subscription: unlimited, LocalBinding: "free-alias", Epoch: 9, Up: 2, Down: 3, ObservedAt: at.Add(2 * time.Second)}, u.Binding{Issuer: li, Subscription: unlimited, LocalBinding: "free-alias", Epoch: 9, Mode: u.Unlimited})
		require(t, err)
		if seq != 2 {
			t.Fatal(seq)
		}
		batch, err := s.Pending(ctx, li, 2)
		require(t, err)
		if len(batch.Events) != 2 || batch.FirstSeq != 1 {
			t.Fatal("pending pair required")
		}
		raw[i] = marshal(t, batch)
		if bytes.Count(raw[i], []byte(`"grantId":`)) != 1 || !bytes.Contains(raw[i], []byte(`"seq":"2"`)) {
			t.Fatal("incorrect mixed projection")
		}

		require(t, db.Close())
	}
	check := func() {
		t.Helper()
		other := startPG(t, ctx)
		defer other.Close()
		var ok bool
		require(t, other.QueryRowContext(ctx, `SELECT (SELECT count(*)=2 AND bool_and(ack_seq=2) FROM fleet_accounting.usage_cursor) AND (SELECT count(*)=4 AND count(grant_id)=2 FROM fleet_accounting.usage_event) AND (SELECT count(*)=2 AND bool_and(used=10) FROM fleet_accounting.byte_grant) AND (SELECT quota=100 AND spent=20 AND reserved=80 AND quarantined=0 FROM fleet_accounting.ledger WHERE subscription_id=$1) AND (SELECT quota IS NULL AND spent=10 AND reserved=0 AND quarantined=0 FROM fleet_accounting.ledger WHERE subscription_id=$2)`, finite, unlimited).Scan(&ok))
		if !ok {
			t.Fatal("unexpected durable totals")
		}
	}

	certs := [2]tls.Certificate{clientCert(t, 101), clientCert(t, 102)}
	var resolves, acquires, releases, checks, localReleases atomic.Int32
	var revoked atomic.Bool
	serve := func(store *p.Store, lose bool) *httptest.Server {
		handler := h.New(store, func(ctx context.Context, leaf *x509.Certificate) (h.Acquire, error) {
			resolves.Add(1)
			idx := -1
			for i, c := range certs {
				if c.Leaf.Equal(leaf) {
					idx = i
				}
			}
			if idx < 0 || revoked.Load() {
				return nil, h.ErrUnauthenticated
			}
			return func(ctx context.Context) (h.Fence, error) {
				if revoked.Load() {
					return h.Fence{}, h.ErrUnauthenticated
				}
				acquires.Add(1)
				return h.Fence{Scope: scopes[idx], Release: func() error { releases.Add(1); return nil }, Verify: func(_ context.Context, b a.Batch) error {
					checks.Add(1)
					if b.Incarnation != scopes[idx].Issuer.Incarnation {
						return a.ErrScope
					}
					for _, e := range b.Events {
						switch e.Seq {
						case 1:
							if e.Subscription != finite || e.LocalCredential != "finite-alias" || e.GrantID != grants[idx] || e.Epoch != 9 || !e.ObservedAt.Equal(at.Add(time.Second)) {
								return a.ErrScope
							}
						case 2:
							if e.Subscription != unlimited || e.LocalCredential != "free-alias" || e.GrantID != "" || e.Epoch != 9 || !e.ObservedAt.Equal(at.Add(2*time.Second)) {
								return a.ErrScope
							}
						default:
							return a.ErrInvalid
						}
					}
					return nil
				}}, nil
			}, nil
		})
		return startTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lose {
				handler.ServeHTTP(drop{w}, r)
			} else {
				handler.ServeHTTP(w, r)
			}
		}), certs[:]...)
	}
	config := func(s *httptest.Server, i int) d.Config {
		root := x509.NewCertPool()
		root.AddCert(s.Certificate())
		return d.Config{Origin: s.URL, Roots: root, Limit: 2, Certificate: certs[i], Acquire: func(ctx context.Context, origin string, pin [32]byte, issuer u.Issuer) (time.Time, func(), error) {
			if origin != s.URL || pin != sha256.Sum256(certs[i].Leaf.Raw) || issuer != readers[i].Issuer {
				return time.Time{}, nil, a.ErrScope
			}
			return time.Now().Add(time.Minute), func() { localReleases.Add(1) }, nil
		}}
	}
	srv := serve(store, true)
	for i, r := range readers {
		db, s := local(t, ctx, paths[i], r)
		ack, err := d.Step(ctx, s, r.Issuer, config(srv, i))
		if !errors.Is(err, d.ErrTransport) || ack != (u.Ack{}) {
			t.Fatalf("lost ACK returned %v %v", ack, err)
		}
		unsent, err := s.PendingUnsent(ctx, r.Issuer, 2)
		require(t, err)
		if !bytes.Equal(marshal(t, unsent), raw[i]) {
			t.Fatal("sent advanced without a response")
		}
		require(t, db.Close())
	}
	srv.Close()
	require(t, pg.Close())
	check()
	t.Log("two committed batches; both responses lost; sent remained zero")
	pg = startPG(t, ctx)
	store = p.New(pg)
	srv = serve(store, false)
	for i, r := range readers {
		altered := bytes.Replace(raw[i], []byte(`"upBytes":"7"`), []byte(`"upBytes":"8"`), 1)
		if bytes.Equal(altered, raw[i]) {
			t.Fatal("invalid negative control")
		}
		for _, tc := range []struct {
			idx     int
			payload []byte
			revoked bool
			status  int
		}{{1 - i, raw[i], false, 409}, {i, altered, false, 409}, {i, raw[i], true, 401}} {
			revoked.Store(tc.revoked)
			c := client(t, srv, certs[tc.idx])
			res, err := c.Post(srv.URL+"/agent/v1/usage/batch", "application/json", bytes.NewReader(tc.payload))
			require(t, err)
			reply, err := io.ReadAll(res.Body)
			require(t, err)
			res.Body.Close()
			c.CloseIdleConnections()
			revoked.Store(false)
			if res.StatusCode != tc.status || bytes.Contains(reply, []byte("ackSeq")) {
				t.Fatalf("unexpected replay status %d, want %d", res.StatusCode, tc.status)
			}
			check()
		}
		cfg := config(srv, i)
		cfg.Limit = 1
		for n := range 2 {
			db, s := local(t, ctx, paths[i], r)
			full, err := s.Pending(ctx, r.Issuer, 2)
			require(t, err)
			if !bytes.Equal(marshal(t, full), raw[i]) {
				t.Fatal("replay changed")
			}
			unsent, err := s.PendingUnsent(ctx, r.Issuer, 1)
			require(t, err)
			if unsent.FirstSeq != uint64(n+1) {
				t.Fatal("wrong sent watermark")
			}
			cfg.Recovery = n == 1
			ack, err := d.Step(ctx, s, r.Issuer, cfg)
			if n == 0 {
				if !errors.Is(err, d.ErrAhead) || ack != (u.Ack{}) {
					t.Fatalf("early ACK accepted %v %v", ack, err)
				}
			} else {
				require(t, err)
				if ack.Seq != "2" || ack.Incarnation != r.Issuer.Incarnation {
					t.Fatal("bad cumulative ACK")
				}
			}
			require(t, db.Close())
			check()
		}
		db, s := local(t, ctx, paths[i], r)
		left, err := s.Pending(ctx, r.Issuer, 2)
		require(t, err)
		if len(left.Events) != 0 {
			t.Fatal("pending after durable acknowledgement")
		}
		require(t, db.Close())
	}
	srv.Close()
	check()
	if resolves.Load() != 12 || acquires.Load() != 10 || releases.Load() != 10 || checks.Load() != 8 || localReleases.Load() != 6 {
		t.Fatalf("guard counts: %d %d %d %d %d", resolves.Load(), acquires.Load(), releases.Load(), checks.Load(), localReleases.Load())
	}
	t.Log("2 SQLite files, mTLS TLS1.3, PG17.5, 4 events, shared 100 spent=20 reserved=80 unlimited=10; conflict, sibling and revoked refused; prefix replay and sent+1 confirmed")
}
