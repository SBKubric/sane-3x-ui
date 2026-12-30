package usagehttp_test

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagehttp"
)

// Pin ephemeral, self-signed client leaves with identical subjects.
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

func expect(t *testing.T, c *http.Client, s *httptest.Server, input string, status int, code string) {
	t.Helper()
	res, err := c.Post(s.URL+path, "application/json", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(raw) > 4096 || res.StatusCode != status || res.Header.Get("Content-Type") != "application/json" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("HTTP %d: %s (%v)", res.StatusCode, raw, err)
	}
	if status == 200 {
		if string(raw) != `{"ackSeq":"1","agentIncarnation":"`+incarnation+`"}` {
			t.Fatalf("unexpected ACK: %s", raw)
		}
		return
	}
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 3 || fields["code"] != code {
		t.Fatalf("unexpected error: %s", raw)
	}
}

// Drop the first response at the point where HTTP would send the committed ACK.
type dropAck struct{ http.ResponseWriter }

func (w dropAck) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w dropAck) WriteHeader(status int) {
	if status == 200 {
		panic(http.ErrAbortHandler)
	}
	w.ResponseWriter.WriteHeader(status)
}

func TestMTLSLostAckReplayUnderCurrentFence(t *testing.T) {
	real, other := clientCert(t, 1), clientCert(t, 2)
	ledger := accounting.NewEscrow()
	issuer := scope().Issuer
	if err := ledger.SetPolicy(accounting.Policy{Subscription: subscription, Epoch: 9, Quota: accounting.Quota{Unlimited: true}}); err != nil {
		t.Fatal(err)
	}
	if err := ledger.InstallReal(issuer); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Bind(issuer, "alias", subscription, 9); err != nil {
		t.Fatal(err)
	}
	var authority sync.RWMutex
	var stale bool
	var calls, checks atomic.Int32
	resolve := func(_ context.Context, leaf *x509.Certificate) (usagehttp.Acquire, error) {
		checks.Add(1)
		if !leaf.Equal(real.Leaf) {
			return nil, usagehttp.ErrUnauthenticated
		}
		authority.RLock()
		defer authority.RUnlock()
		if stale {
			return nil, accounting.ErrStale
		}
		return func(context.Context) (usagehttp.Fence, error) {
			authority.RLock()
			if stale {
				authority.RUnlock()
				return usagehttp.Fence{}, accounting.ErrStale
			}
			return usagehttp.Fence{Scope: scope(), Verify: func(_ context.Context, b accounting.Batch) error {
				if len(b.Events) != 1 || !b.Events[0].ObservedAt.Equal(time.Date(2026, 12, 24, 11, 0, 0, 123456789, time.UTC)) {
					return accounting.ErrConflict
				}
				return nil
			}, Release: func() error { authority.RUnlock(); return nil }}, nil
		}, nil
	}
	held := func() {
		if authority.TryLock() {
			authority.Unlock()
			t.Error("issuer not fenced through store call")
		}
	}
	store := storeFunc(func(_ context.Context, s pgstore.UsageScope, b accounting.Batch) (uint64, error) {
		calls.Add(1)
		held()
		defer held()
		return ledger.ApplyUsage(s.Issuer, b)
	})
	h := usagehttp.New(store, resolve)
	var drop atomic.Bool
	drop.Store(true)
	s := startTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if drop.Swap(false) {
			w = dropAck{w}
		}
		h.ServeHTTP(w, r)
	}), real, other)
	c := client(t, s, real)
	res, err := c.Post(s.URL+path, "application/json", strings.NewReader(body))
	if res != nil {
		res.Body.Close()
	}
	if !errors.Is(err, io.EOF) || calls.Load() != 1 {
		t.Fatalf("expected lost response after first commit, got %v calls=%d", err, calls.Load())
	}
	checkSpent := func() {
		t.Helper()
		balance, err := ledger.Balance(subscription, 9)
		if err != nil || balance.Spent != 10 {
			t.Fatalf("spent=%d err=%v", balance.Spent, err)
		}
	}
	checkSpent()
	expect(t, c, s, body, 200, "")
	expect(t, c, s, strings.Replace(body, `"upBytes":"7"`, `"upBytes":"8"`, 1), 409, "CONFLICT")
	expect(t, c, s, `{`, 400, "INVALID_SYNTAX")
	expect(t, c, s, "", 400, "INVALID_SYNTAX")
	expect(t, c, s, body+strings.Repeat(" ", 1<<20), 400, "INVALID_SYNTAX")
	expect(t, client(t, s, other), s, body, 401, "UNAUTHENTICATED")
	if !authority.TryLock() {
		t.Fatal("guard leaked")
	}
	stale = true
	authority.Unlock()
	expect(t, c, s, body, 409, "STALE_REVISION")
	if calls.Load() != 3 || checks.Load() != 8 {
		t.Fatalf("store=%d resolver=%d", calls.Load(), checks.Load())
	}
	checkSpent()
}

func TestMTLSRejectsMissingAndUntrustedClientBeforeHTTP(t *testing.T) {
	var httpCalls atomic.Int32
	s := startTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		usagehttp.New(unexpected(t), allow).ServeHTTP(w, r)
	}), clientCert(t, 1))
	for _, c := range []*http.Client{client(t, s), client(t, s, clientCert(t, 2))} {
		res, err := c.Post(s.URL+path, "application/json", strings.NewReader(body))
		if res != nil {
			res.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "remote error: tls:") || httpCalls.Load() != 0 {
			t.Fatalf("expected server TLS alert before HTTP: %v", err)
		}
	}
}

func TestMTLSRevokedDuringUpload(t *testing.T) {
	real := clientCert(t, 1)
	var revoked, checked, rechecked atomic.Bool
	resolve := func(ctx context.Context, leaf *x509.Certificate) (usagehttp.Acquire, error) {
		if !leaf.Equal(real.Leaf) || revoked.Load() {
			return nil, usagehttp.ErrUnauthenticated
		}
		checked.Store(true)
		acquire, _ := allow(ctx, leaf)
		return func(ctx context.Context) (usagehttp.Fence, error) {
			rechecked.Store(true)
			if revoked.Load() {
				return usagehttp.Fence{}, usagehttp.ErrUnauthenticated
			}
			return acquire(ctx)
		}, nil
	}
	s := startTLS(t, usagehttp.New(unexpected(t), resolve), real)
	c := client(t, s, real)
	cfg := c.Transport.(*http.Transport).TLSClientConfig
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", s.Listener.Addr().String(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n", path, len(body)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	interim, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	interim.Body.Close()
	if interim.StatusCode != 100 || !checked.Load() || rechecked.Load() {
		t.Fatal("expected preauthorization before body and no held guard")
	}
	revoked.Store(true)
	if _, err := io.WriteString(conn, body); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 401 || !rechecked.Load() {
		t.Fatalf("revocation during upload: HTTP %d", res.StatusCode)
	}
	expect(t, c, s, body, 401, "UNAUTHENTICATED")
}
