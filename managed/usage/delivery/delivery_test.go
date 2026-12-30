package delivery

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coinman-dev/3ax-ui/v2/managed/usage"
	_ "github.com/mattn/go-sqlite3"
)

var issuer = usage.Issuer{
	Chain: "a0000000-0000-4000-8000-000000000001", Node: "a0000000-0000-4000-8000-000000000002",
	Assignment: "a0000000-0000-4000-8000-000000000003", Generation: 7,
	Incarnation: "a0000000-0000-4000-8000-000000000004",
}

func open(t *testing.T, path string) (*sql.DB, *usage.Store) {
	t.Helper()
	db, err := sql.Open("sqlite3", path+"?_busy_timeout=500&_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := usage.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Bind(t.Context(), usage.Reader{Issuer: issuer, ID: "private-reader"}); err != nil {
		t.Fatal(err)
	}
	return db, store
}

func seed(t *testing.T, store *usage.Store, n int, alias string) {
	t.Helper()
	const sub = "a0000000-0000-4000-8000-000000000005"
	b := usage.Binding{Issuer: issuer, Subscription: sub, LocalBinding: alias, Epoch: 9, Mode: usage.Unlimited}
	for j := 1; j <= n; j++ {
		d := usage.Delta{SourceID: fmt.Sprintf("private-source-%d", j), Subscription: sub, LocalBinding: alias, Epoch: 9, Up: 1<<53 + 1, Down: 4, ObservedAt: time.Date(2026, 1, 1, 0, 0, j, 123, time.UTC)}
		if seq, err := store.Append(t.Context(), usage.Reader{Issuer: issuer, ID: "private-reader"}, d, b); err != nil || seq != uint64(j) {
			t.Fatalf("append %d: %d, %v", j, seq, err)
		}
	}
}

func cursors(t *testing.T, s *usage.Store, pending, unsent uint64) {
	t.Helper()
	p, err := s.Pending(t.Context(), issuer, 1)
	if err != nil || p.FirstSeq != pending {
		t.Fatalf("pending=%d (%v), want %d", p.FirstSeq, err, pending)
	}
	u, err := s.PendingUnsent(t.Context(), issuer, 1)
	if err != nil || u.FirstSeq != unsent {
		t.Fatalf("unsent=%d (%v), want %d", u.FirstSeq, err, unsent)
	}
}

func clientCert(t *testing.T) tls.Certificate {
	t.Helper()
	return certificate(t, x509.ExtKeyUsageClientAuth, time.Now().Add(time.Hour))
}

func certificate(t *testing.T, usage x509.ExtKeyUsage, until time.Time) tls.Certificate {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: until,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key, Leaf: leaf}
}

func fixture(t *testing.T, auth tls.ClientAuthType, h http.HandlerFunc) Config {
	t.Helper()
	cert := clientCert(t)
	roots := x509.NewCertPool()
	roots.AddCert(cert.Leaf)
	var held atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !held.Load() || r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || len(r.TLS.VerifiedChains) == 0 || !r.TLS.VerifiedChains[0][0].Equal(cert.Leaf) {
			t.Error("missing current verified REAL")
		}
		if r.Method != "POST" || r.RequestURI != "/agent/v1/usage/batch" || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Content-Encoding") != "" {
			t.Error("unexpected request envelope")
		}
		h(w, r)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{ClientAuth: auth, ClientCAs: roots, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	servers := x509.NewCertPool()
	servers.AddCert(srv.Certificate())
	return Config{Origin: srv.URL, Roots: servers, Certificate: cert, Limit: 2,
		Acquire: func(ctx context.Context, origin string, fingerprint [32]byte, who usage.Issuer) (time.Time, func(), error) {
			if _, ok := ctx.Deadline(); !ok || origin != srv.URL || fingerprint != sha256.Sum256(cert.Leaf.Raw) || who != issuer || !held.CompareAndSwap(false, true) {
				return time.Time{}, nil, errors.New("private denial")
			}
			return time.Now().Add(time.Minute), func() { held.Store(false) }, nil
		}}
}

func receipt(seq string) string {
	return `{"ackSeq":"` + seq + `","agentIncarnation":"` + issuer.Incarnation + `"}`
}

func reply(w http.ResponseWriter, seq string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, receipt(seq))
}

func TestStepSendsExactPendingAndCommitsBeforeRelease(t *testing.T) {
	_, store := open(t, filepath.Join(t.TempDir(), "usage.db"))
	seed(t, store, 3, "счётчик-α")
	batch, err := store.Pending(t.Context(), issuer, 2)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(batch)
	if err != nil || !bytes.Contains(want, []byte(`"upBytes":"9007199254740993"`)) || bytes.Contains(want, []byte("private-")) {
		t.Fatal("invalid fixture", err)
	}
	var calls atomic.Int32
	cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, want) {
			t.Error("not the selected CE batch")
		}
		reply(w, "2")
	})
	acquire := cfg.Acquire
	released := false
	cfg.Acquire = func(ctx context.Context, origin string, fp [32]byte, i usage.Issuer) (time.Time, func(), error) {
		until, release, err := acquire(ctx, origin, fp, i)
		if err != nil {
			return time.Time{}, nil, err
		}
		return until, func() {
			defer release()
			released = true
			cursors(t, store, 3, 3)
		}, nil
	}
	got, err := Step(t.Context(), store, issuer, cfg)
	if err != nil || got != (usage.Ack{Incarnation: issuer.Incarnation, Seq: "2"}) || calls.Load() != 1 || !released {
		t.Fatalf("receipt=%v err=%v requests=%d released=%t", got, err, calls.Load(), released)
	}
}

func TestNoReceiptForInvalidACK(t *testing.T) {
	good := receipt("2")
	for _, tc := range []struct{ name, body string }{
		{"partial", receipt("1")},
		{"zero", receipt("0")},
		{"leading-zero", receipt("02")},
		{"overflow", receipt("18446744073709551616")},
		{"foreign", strings.Replace(good, issuer.Incarnation, issuer.Node, 1)},
		{"duplicate", `{"ackSeq":"1",` + good[1:]},
		{"escaped-duplicate", `{"agentIncarnat\u0069on":"other",` + good[1:]},
		{"case", strings.Replace(good, "ackSeq", "AckSeq", 1)},
		{"extra", `{"private":true,` + good[1:]},
		{"trailing", good + `{}`},
		{"numeric", strings.Replace(good, `"2"`, `2`, 1)},
		{"null", strings.Replace(good, `"2"`, `null`, 1)},
		{"missing", `{"ackSeq":"2"}`},
		{"invalid-utf8", good + "\xff"},
		{"oversize", good + strings.Repeat(" ", 4097-len(good))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
			seed(t, s, 2, "test")
			cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			})
			got, err := Step(t.Context(), s, issuer, cfg)
			if got != (usage.Ack{}) || !errors.Is(err, ErrReceipt) {
				t.Errorf("invalid ACK: %v, %v", got, err)
			}
			cursors(t, s, 1, 0)
		})
	}
}

func TestNoReceiptForInvalidEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		header http.Header
	}{
		{"redirect", 307, http.Header{"Location": {"/agent/v1/usage/batch"}}},
		{"wrong-status", 201, nil},
		{"media-type", 200, http.Header{"Content-Type": {"text/plain"}}},
		{"duplicate-media", 200, http.Header{"Content-Type": {"application/json", "application/json"}}},
		{"encoded", 200, http.Header{"Content-Encoding": {"gzip"}}},
		{"trailer", 200, http.Header{"Trailer": {"Content-Type"}}},
		{"truncated", 200, http.Header{"Content-Length": {"500"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
			seed(t, s, 1, "test")
			var calls atomic.Int32
			cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				for k, v := range tc.header {
					w.Header()[k] = v
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, receipt("1"))
			})
			got, err := Step(t.Context(), s, issuer, cfg)
			if got != (usage.Ack{}) || !errors.Is(err, ErrReceipt) || calls.Load() != 1 {
				t.Errorf("invalid envelope: %v, %v calls=%d", got, err, calls.Load())
			}
			cursors(t, s, 1, 0)
		})
	}
}

func TestLostResponseAndShortReplayAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	db, s := open(t, path)
	seed(t, s, 2, "local-α")
	pending := func(count int) []byte {
		b, err := s.Pending(t.Context(), issuer, count)
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	full, first := pending(2), pending(1)
	restart := func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, s = open(t, path)
	}
	var calls atomic.Int32
	cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch calls.Add(1) {
		case 1:
			if !bytes.Equal(body, full) {
				t.Error("initial payload")
			}
			// The receiver may have committed; lose the entire HTTP response.
			panic(http.ErrAbortHandler)
		case 2:
			if !bytes.Equal(body, first) {
				t.Error("not an exact prefix replay")
			}
		case 3:
			var batch usage.Batch
			if json.Unmarshal(body, &batch) != nil || batch.FirstSeq != 2 || len(batch.Events) != 1 || batch.Events[0].Seq != 2 {
				t.Error("did not select sent+1")
			}
		default:
			t.Error("unexpected retry")
		}
		reply(w, "2")
	})
	if ack, err := Step(t.Context(), s, issuer, cfg); ack != (usage.Ack{}) || !errors.Is(err, ErrTransport) || calls.Load() != 1 {
		t.Fatalf("loss: %v %v; calls=%d", ack, err, calls.Load())
	}
	restart()
	cursors(t, s, 1, 1)
	if !bytes.Equal(pending(2), full) {
		t.Fatal("replay changed")
	}
	cfg.Limit = 1
	ack, err := Step(t.Context(), s, issuer, cfg)
	if ack != (usage.Ack{}) || !errors.Is(err, ErrAhead) || calls.Load() != 2 {
		t.Fatalf("ack ahead: %v %v; calls=%d", ack, err, calls.Load())
	}
	restart()
	cursors(t, s, 1, 2)
	if !bytes.Equal(pending(2), full) {
		t.Fatal("clamped ACK")
	}
	cfg.Recovery = true
	if ack, err = Step(t.Context(), s, issuer, cfg); err != nil || ack != (usage.Ack{Incarnation: issuer.Incarnation, Seq: "2"}) {
		t.Fatalf("recover sent+1: %v %v", ack, err)
	}
	restart()
	cursors(t, s, 0, 0)
	cfg.Recovery = false
	if ack, err = Step(t.Context(), s, issuer, cfg); err != nil || ack != (usage.Ack{}) || calls.Load() != 3 {
		t.Fatalf("empty: %v %v; calls=%d", ack, err, calls.Load())
	}
}

func TestLocalWriteFailureReplaysWithoutForgingReceipt(t *testing.T) {
	for _, col := range []string{"sent_seq", "ack_seq"} {
		t.Run(col, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "usage.db")
			db, s := open(t, path)
			seed(t, s, 2, "alias")
			if _, err := db.Exec(`CREATE TRIGGER refusal BEFORE UPDATE OF ` + col + ` ON managed_usage_cursor BEGIN SELECT RAISE(IGNORE); END`); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
				var b usage.Batch
				call := calls.Add(1)
				if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.FirstSeq != 1 || (call == 1 && len(b.Events) != 2) || (call == 2 && len(b.Events) != 1) {
					t.Error("unexpected replay range")
				}
				reply(w, "2")
			})
			refused(t, t.Context(), s, issuer, cfg, ErrStore)
			if calls.Load() != 1 {
				t.Fatal("wrong request count")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, s = open(t, path)
			if _, err := db.Exec(`DROP TRIGGER refusal`); err != nil {
				t.Fatal(err)
			}
			cfg.Limit = 1
			if col == "sent_seq" {
				cursors(t, s, 1, 1)
				refused(t, t.Context(), s, issuer, cfg, ErrAhead)
				cursors(t, s, 1, 2)
			} else {
				cursors(t, s, 1, 0)
				if ack, err := Step(t.Context(), s, issuer, cfg); err != nil || ack.Seq != "2" {
					t.Fatalf("valid cumulative ACK: %v, %v", ack, err)
				}
				cursors(t, s, 0, 0)
			}
			if calls.Load() != 2 {
				t.Fatal("implicit retry")
			}
		})
	}
}

func TestNoReceiptAfterLocalFence(t *testing.T) {
	db, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
	seed(t, s, 1, "alias")
	cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
		if err := s.Fence(r.Context(), issuer); err != nil {
			t.Error(err)
		}
		reply(w, "1")
	})
	refused(t, t.Context(), s, issuer, cfg, ErrStore)
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM managed_usage_cursor WHERE state=0 AND ack_seq=zeroblob(8) AND sent_seq=zeroblob(8)`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("fence: %d %v", count, err)
	}
}

func TestRejectInvalidCalendarBeforeSend(t *testing.T) {
	_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
	const sub = "a0000000-0000-4000-8000-000000000005"
	d := usage.Delta{SourceID: "source", Subscription: sub, LocalBinding: "alias", ObservedAt: time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)}
	b := usage.Binding{Issuer: issuer, Subscription: sub, LocalBinding: "alias", Mode: usage.Unlimited}
	if _, err := s.Append(t.Context(), usage.Reader{Issuer: issuer, ID: "private-reader"}, d, b); err != nil {
		t.Fatal(err)
	}
	cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) { t.Error("invalid timestamp sent"); reply(w, "1") })
	refused(t, t.Context(), s, issuer, cfg, ErrBatch)
	cursors(t, s, 1, 1)
}
func TestBufferedFiniteUsageDoesNotRefreshGrant(t *testing.T) {
	_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
	reader := usage.Reader{Issuer: issuer, ID: "private-reader"}
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	grant := usage.Grant{Issuer: issuer, ID: "a0000000-0000-4000-8000-000000000006",
		Subscription: "a0000000-0000-4000-8000-000000000007", Epoch: 2, Amount: 10, NotBefore: start, NotAfter: start.Add(time.Hour)}
	b := usage.Binding{Issuer: issuer, Subscription: grant.Subscription, LocalBinding: "finite", Epoch: grant.Epoch, Mode: usage.Finite, Grant: &grant}
	d := usage.Delta{Subscription: grant.Subscription, LocalBinding: "finite", SourceID: "private-sample", Epoch: grant.Epoch,
		GrantID: grant.ID, Up: 7, Down: 3, ObservedAt: grant.NotAfter.Add(-time.Nanosecond)}
	if _, err := s.Append(t.Context(), reader, d, b); err != nil {
		t.Fatal(err)
	}
	cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Contains(body, []byte(`"grantId":"`+grant.ID+`"`)) || !bytes.Contains(body, []byte(`"observedAt":"2025-01-01T00:59:59.999999999Z"`)) || bytes.Contains(body, []byte("private-")) {
			t.Error("grant or sample changed")
		}
		reply(w, "1")
	})
	if ack, err := Step(t.Context(), s, issuer, cfg); err != nil || ack.Seq != "1" {
		t.Fatalf("buffered usage: %v, %v", ack, err)
	}
	d.SourceID = "another-observation"
	if _, err := s.Append(t.Context(), reader, d, b); !errors.Is(err, usage.ErrConflict) {
		t.Fatalf("debit refreshed: %v", err)
	}
	cursors(t, s, 0, 0)
}
