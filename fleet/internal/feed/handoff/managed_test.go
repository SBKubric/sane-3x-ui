package handoff_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

type countAuth struct {
	calls atomic.Int32
	paths []string
	err   error
}

func (a *countAuth) Authenticate(r *http.Request) (feed.Caller, error) {
	a.calls.Add(1)
	a.paths = append(a.paths, r.URL.Path)
	if a.err != nil {
		return feed.Caller{}, a.err
	}
	return feed.Caller{Kind: "FEED_BEARER", AccountID: "acct", SubscriptionID: "sub",
		BearerRevision: "rev", CredentialCurrent: true}, nil
}

type harness struct {
	auth  *countAuth
	loads atomic.Int32
	keys  []delivery.ReadKey
	h     http.Handler
}

func newHarness(t *testing.T, load func(context.Context, delivery.ReadKey) (handoff.Records, error)) *harness {
	t.Helper()
	hs := &harness{auth: &countAuth{}}
	hs.h = handoff.NewManaged(handoff.ManagedConfig{
		Authenticator: hs.auth,
		Load: func(ctx context.Context, k delivery.ReadKey) (handoff.Records, error) {
			hs.loads.Add(1)
			hs.keys = append(hs.keys, k)
			return load(ctx, k)
		},
		Query: feed.Query{Representation: "vless-list", Protocols: []string{"VLESS"}},
		Now:   func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
	})
	return hs
}

func serve(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestManagedRejectsOtherPathsWithoutAuthOrLoad(t *testing.T) {
	hs := newHarness(t, func(context.Context, delivery.ReadKey) (handoff.Records, error) {
		t.Fatal("load must not run")
		return handoff.Records{}, nil
	})
	for _, target := range []string{
		"/", "/sub", "/sub/", "/sub/abc/", "/sub/abc/def", "//sub/abc", "/sub//abc",
		"/other/abc", "/SUB/abc", "/sub/.", "/sub/..", "/sub/%2e", "/sub/%2E%2e",
		"/sub/a%2fb", "/sub/a%2Fb", "/sub/a%5cb", "/sub/a%5Cb", "/sub/./abc", "/json/abc",
		"/sub/a/../b", "/sub/%2e%2e/x",
	} {
		rec := serve(hs.h, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%q: status %d, want 404", target, rec.Code)
		}
		if rec.Header().Get("Location") != "" {
			t.Errorf("%q: redirected", target)
		}
		if strings.Contains(rec.Body.String(), "abc") || strings.Contains(rec.Body.String(), "sub/") {
			t.Errorf("%q: path echoed", target)
		}
	}
	if hs.auth.calls.Load() != 0 || hs.loads.Load() != 0 {
		t.Fatalf("auth=%d loads=%d, want none", hs.auth.calls.Load(), hs.loads.Load())
	}
}

func TestManagedWrongMethodIsDeliveryOwned(t *testing.T) {
	hs := newHarness(t, func(context.Context, delivery.ReadKey) (handoff.Records, error) {
		t.Fatal("load must not run")
		return handoff.Records{}, nil
	})
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead} {
		rec := serve(hs.h, m, "/sub/abc")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
			t.Errorf("%s: status %d allow %q", m, rec.Code, rec.Header().Get("Allow"))
		}
	}
	if hs.loads.Load() != 0 {
		t.Fatal("load ran")
	}
}

func TestManagedAuthFailureNeverLoads(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code int
	}{
		"unauthenticated": {feed.ErrUnauthenticated, http.StatusUnauthorized},
		"scope":           {feed.ErrScopeDenied, http.StatusForbidden},
		"unknown":         {errors.New("backend"), http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			hs := newHarness(t, func(context.Context, delivery.ReadKey) (handoff.Records, error) {
				t.Fatal("load must not run")
				return handoff.Records{}, nil
			})
			hs.auth.err = tc.err
			rec := serve(hs.h, http.MethodGet, "/sub/abc")
			if rec.Code != tc.code || hs.loads.Load() != 0 {
				t.Fatalf("status %d loads %d", rec.Code, hs.loads.Load())
			}
		})
	}
}

func TestManagedAuthenticatorSeesOriginalPath(t *testing.T) {
	hs := newHarness(t, func(context.Context, delivery.ReadKey) (handoff.Records, error) {
		return handoff.Records{}, errors.New("stop")
	})
	serve(hs.h, http.MethodGet, "/sub/token-1")
	if len(hs.auth.paths) == 0 || hs.auth.paths[0] != "/sub/token-1" {
		t.Fatalf("authenticator paths %v", hs.auth.paths)
	}
}

func TestManagedLoadFailuresFailWholeResponse(t *testing.T) {
	secret := "SECRET-LOAD-DETAIL"
	for name, loadErr := range map[string]error{
		"generic":     errors.New(secret),
		"unavailable": feed.ErrUnavailable,
		"canceled":    context.Canceled,
	} {
		t.Run(name, func(t *testing.T) {
			hs := newHarness(t, func(context.Context, delivery.ReadKey) (handoff.Records, error) {
				return handoff.Records{}, loadErr
			})
			rec := serve(hs.h, http.MethodGet, "/sub/abc")
			if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), `"UNAVAILABLE"`) {
				t.Fatal("load error must be an untrusted failure, not a confirmed miss")
			}
			if hs.loads.Load() != 1 {
				t.Fatalf("loads %d, want 1", hs.loads.Load())
			}
		})
	}
}

func TestManagedInvalidRecordsFailClosedAfterOneLoad(t *testing.T) {
	hs := newHarness(t, func(context.Context, delivery.ReadKey) (handoff.Records, error) {
		return handoff.Records{}, nil // empty scope, no receipt: NewReadSet rejects
	})
	rec := serve(hs.h, http.MethodGet, "/sub/abc")
	if rec.Code != http.StatusServiceUnavailable || hs.loads.Load() != 1 {
		t.Fatalf("status %d loads %d", rec.Code, hs.loads.Load())
	}
	if hs.keys[0] != (delivery.ReadKey{AccountID: "acct", SubscriptionID: "sub", BearerRevision: "rev", Representation: "vless-list"}) {
		t.Fatalf("load key %+v", hs.keys[0])
	}
}

func TestManagedNoCacheBetweenRequests(t *testing.T) {
	hs := newHarness(t, func(context.Context, delivery.ReadKey) (handoff.Records, error) {
		return handoff.Records{}, errors.New("x")
	})
	serve(hs.h, http.MethodGet, "/sub/abc")
	serve(hs.h, http.MethodGet, "/sub/abc")
	if hs.loads.Load() != 2 {
		t.Fatalf("loads %d, want 2", hs.loads.Load())
	}
}

func TestManagedClonesQueryProtocols(t *testing.T) {
	protocols := []string{"VLESS"}
	auth := &countAuth{}
	var loads atomic.Int32
	h := handoff.NewManaged(handoff.ManagedConfig{
		Authenticator: auth,
		Load: func(context.Context, delivery.ReadKey) (handoff.Records, error) {
			loads.Add(1)
			return handoff.Records{}, errors.New("x")
		},
		Query: feed.Query{Representation: "vless-list", Protocols: protocols},
		Now:   time.Now,
	})
	protocols[0] = "OTHER" // caller mutation after construction must not matter
	serve(h, http.MethodGet, "/sub/abc")
	if loads.Load() != 1 {
		t.Fatalf("loads %d, want 1 (policy was not cloned)", loads.Load())
	}
}
