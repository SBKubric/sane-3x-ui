package usagehttp_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagehttp"
)

type timedWriter struct {
	*httptest.ResponseRecorder
	read, write time.Time
}

func (w *timedWriter) SetReadDeadline(d time.Time) error  { w.read = d; return nil }
func (w *timedWriter) SetWriteDeadline(d time.Time) error { w.write = d; return nil }

func TestOneDeadlineAcrossIOAndCommit(t *testing.T) {
	for _, tc := range []string{"default", "caller", "certificate"} {
		t.Run(tc, func(t *testing.T) {
			r := request()
			var earlier time.Time
			switch tc {
			case "caller":
				ctx, cancel := context.WithTimeout(r.Context(), time.Second)
				defer cancel()
				r = r.WithContext(ctx)
				earlier, _ = ctx.Deadline()
			case "certificate":
				earlier = time.Now().Add(time.Second)
				r.TLS.VerifiedChains[0][0].NotAfter = earlier
			}
			w := &timedWriter{ResponseRecorder: httptest.NewRecorder()}
			var deadline time.Time
			resolve := func(ctx context.Context, leaf *x509.Certificate) (usagehttp.Acquire, error) {
				deadline, _ = ctx.Deadline()
				if deadline.IsZero() || time.Until(deadline) > 5*time.Second || (!earlier.IsZero() && !deadline.Equal(earlier)) {
					t.Error("deadline not bounded")
				}
				return allow(ctx, leaf)
			}
			store := storeFunc(func(ctx context.Context, _ pgstore.UsageScope, _ accounting.Batch) (uint64, error) {
				d, ok := ctx.Deadline()
				if !ok || !d.Equal(deadline) || !w.read.Equal(d) || !w.write.Equal(d) {
					t.Error("budget was lost or renewed")
				}
				return 1, nil
			})
			usagehttp.New(store, resolve).ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
		})
	}
}

func TestCancellationCannotYieldAck(t *testing.T) {
	for _, stage := range []string{"initial", "resolve", "body", "acquire", "verify", "commit", "release"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := request().WithContext(ctx)
			released, committed, acquired := false, false, false
			if stage == "initial" {
				cancel()
			}
			r.Body = readHook{r.Body, func() {
				if stage == "body" {
					cancel()
				} else if ctx.Err() != nil {
					t.Error("read after cancel")
				}
			}}
			resolve := func(context.Context, *x509.Certificate) (usagehttp.Acquire, error) {
				if ctx.Err() != nil {
					t.Error("resolved after cancel")
				}
				if stage == "resolve" {
					cancel()
				}
				return func(context.Context) (usagehttp.Fence, error) {
					if ctx.Err() != nil {
						t.Error("acquired after cancel")
					}
					acquired = true
					if stage == "acquire" {
						cancel()
					}
					return usagehttp.Fence{Scope: scope(), Verify: func(context.Context, accounting.Batch) error {
						if ctx.Err() != nil {
							t.Error("verified after cancel")
						}
						if stage == "verify" {
							cancel()
						}
						return nil
					}, Release: func() error {
						released = true
						if stage == "release" {
							cancel()
						}
						return nil
					}}, nil
				}, nil
			}
			store := storeFunc(func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error) {
				committed = true
				if stage == "commit" {
					cancel()
				}
				return 1, nil
			})
			w := httptest.NewRecorder()
			usagehttp.New(store, resolve).ServeHTTP(w, r)
			assertError(t, w, 503, "UNAVAILABLE")
			if acquired != released || committed != (stage == "commit" || stage == "release") {
				t.Fatalf("acquire=%t release=%t commit=%t", acquired, released, committed)
			}
		})
	}
}

type readHook struct {
	io.ReadCloser
	before func()
}

func (r readHook) Read(b []byte) (int, error) { r.before(); return r.ReadCloser.Read(b) }

func TestUnverifiedPeerNotResolvedOrRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*http.Request)
	}{
		{"plaintext", func(r *http.Request) { r.TLS = nil }},
		{"old-tls", func(r *http.Request) { r.TLS.Version = tls.VersionTLS12 }},
		{"incomplete", func(r *http.Request) { r.TLS.HandshakeComplete = false }},
		{"presented-only", func(r *http.Request) { r.TLS.VerifiedChains = nil }},
		{"empty-chain", func(r *http.Request) { r.TLS.VerifiedChains[0] = nil }},
		{"nil-leaf", func(r *http.Request) { r.TLS.VerifiedChains[0][0] = nil }},
		{"wrong-leaf", func(r *http.Request) { r.TLS.PeerCertificates[0] = &x509.Certificate{Raw: []byte("other")} }},
		{"expired", func(r *http.Request) { r.TLS.VerifiedChains[0][0].NotAfter = time.Now() }},
		{"future", func(r *http.Request) { r.TLS.VerifiedChains[0][0].NotBefore = time.Now().Add(time.Hour) }},
		{"expired-ca", func(r *http.Request) {
			r.TLS.VerifiedChains[0] = append(r.TLS.VerifiedChains[0], &x509.Certificate{Raw: []byte("ca"), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now()})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request()
			tc.alter(r)
			r.Header.Set("X-Forwarded-Client-Cert", "verified")
			r.Body = readHook{r.Body, func() { t.Error("read unauthenticated body") }}
			resolve := func(context.Context, *x509.Certificate) (usagehttp.Acquire, error) {
				t.Error("resolved unverified peer")
				return nil, errors.New("private")
			}
			w := httptest.NewRecorder()
			usagehttp.New(unexpected(t), resolve).ServeHTTP(w, r)
			assertError(t, w, 401, "UNAUTHENTICATED")
		})
	}
}

func TestAuthorityBeforeReadAndUnderFence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"revoked", fmt.Errorf("private: %w", usagehttp.ErrUnauthenticated), 401, "UNAUTHENTICATED"},
		{"wrong-role", accounting.ErrScope, 403, "SCOPE_DENIED"},
		{"stale", accounting.ErrStale, 409, "STALE_REVISION"},
		{"unavailable", errors.New("private"), 503, "UNAVAILABLE"},
	} {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/atRead=%v", tc.name, during), func(t *testing.T) {
				r := request()
				read := false
				r.Body = readHook{r.Body, func() { read = true }}
				resolve := func(context.Context, *x509.Certificate) (usagehttp.Acquire, error) {
					if read {
						t.Error("body read before authorization")
					}
					if !during {
						return nil, tc.err
					}
					return func(context.Context) (usagehttp.Fence, error) {
						if !read {
							t.Fatal("guard entered before upload")
						}
						return usagehttp.Fence{}, tc.err
					}, nil
				}
				w := httptest.NewRecorder()
				usagehttp.New(unexpected(t), resolve).ServeHTTP(w, r)
				assertError(t, w, tc.status, tc.code)
				if read != during {
					t.Fatalf("read=%v", read)
				}
			})
		}
	}
}

func TestTypedNilStoreUnavailable(t *testing.T) {
	w := httptest.NewRecorder()
	usagehttp.New(storeFunc(nil), allow).ServeHTTP(w, request())
	assertError(t, w, 503, "UNAVAILABLE")
}

func TestFenceFailures(t *testing.T) {
	for _, at := range []string{"no-store", "no-resolver", "no-acquire", "no-release", "no-verify", "expiry", "release"} {
		t.Run(at, func(t *testing.T) {
			calls, releases := 0, 0
			resolve := func(ctx context.Context, leaf *x509.Certificate) (usagehttp.Acquire, error) {
				if at == "no-acquire" {
					return nil, nil
				}
				a, _ := allow(ctx, leaf)
				return func(ctx context.Context) (usagehttp.Fence, error) {
					f, _ := a(ctx)
					f.Release = func() error {
						releases++
						if at == "release" {
							return errors.New("private")
						}
						return nil
					}
					switch at {
					case "no-release":
						f.Release = nil
					case "no-verify":
						f.Verify = nil
					case "expiry":
						f.Verify = func(_ context.Context, b accounting.Batch) error {
							expiry := time.Date(2026, 12, 24, 11, 0, 0, 123456789, time.UTC)
							if !b.Events[0].ObservedAt.Before(expiry) {
								return accounting.ErrConflict
							}
							return nil
						}
					}
					return f, nil
				}, nil
			}
			if at == "no-resolver" {
				resolve = nil
			}
			h := usagehttp.New(storeFunc(func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error) { calls++; return 1, nil }), resolve)
			if at == "no-store" {
				h = usagehttp.New(nil, resolve)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, request())
			if at == "expiry" {
				assertError(t, w, 409, "CONFLICT")
			} else {
				assertError(t, w, 503, "UNAVAILABLE")
			}
			if (at == "release" && calls != 1) || (at != "release" && calls != 0) {
				t.Fatalf("calls=%d", calls)
			}
			if (at == "no-verify" || at == "expiry" || at == "release") && releases != 1 {
				t.Fatalf("releases=%d", releases)
			}
		})
	}
}
