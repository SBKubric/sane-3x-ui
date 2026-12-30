package usagehttp_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagehttp"
)

func allow(context.Context, *x509.Certificate) (usagehttp.Acquire, error) {
	return func(context.Context) (usagehttp.Fence, error) {
		return usagehttp.Fence{Scope: scope(), Verify: func(context.Context, accounting.Batch) error { return nil }, Release: func() error { return nil }}, nil
	}, nil
}

func unexpected(t *testing.T) storeFunc {
	return func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error) {
		t.Error("unexpected store call")
		return 1, nil
	}
}

func assertError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var fields map[string]any
	if w.Code != status || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Location") != "" || w.Body.Len() > 4096 || json.Unmarshal(w.Body.Bytes(), &fields) != nil || len(fields) != 3 || fields["code"] != code || fields["retryable"] != (status == 503) {
		t.Fatalf("got %d %q, want %d %s", w.Code, w.Body, status, code)
	}
	msg, _ := fields["message"].(string)
	if msg == "" || strings.Contains(msg, "alias") || strings.Contains(msg, incarnation) || strings.Contains(msg, "private") {
		t.Fatal("empty or unsafe message")
	}
}

func TestUnconfirmedStoreNeverAcknowledged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		ack    uint64
		status int
		code   string
	}{
		{"ambiguous", errors.New("private"), 1, 503, "UNAVAILABLE"},
		{"short", nil, 0, 503, "UNAVAILABLE"},
		{"canceled", context.Canceled, 1, 503, "UNAVAILABLE"},
		{"timeout", context.DeadlineExceeded, 1, 503, "UNAVAILABLE"},
		{"scope", fmt.Errorf("private: %w", accounting.ErrScope), 1, 403, "SCOPE_DENIED"},
		{"stale", accounting.ErrStale, 1, 409, "STALE_REVISION"},
		{"conflict", accounting.ErrConflict, 1, 409, "CONFLICT"},
		{"overflow", accounting.ErrOverflow, 1, 409, "CONFLICT"},
		{"idempotency", accounting.ErrIdempotency, 1, 409, "IDEMPOTENCY_CONFLICT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			store := storeFunc(func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error) {
				calls++
				return tc.ack, tc.err
			})
			w := httptest.NewRecorder()
			usagehttp.New(store, allow).ServeHTTP(w, request())
			assertError(t, w, tc.status, tc.code)
			if calls != 1 {
				t.Fatalf("store calls=%d", calls)
			}
		})
	}
}

func TestWireRejectionsReleaseWithoutCommit(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		status      int
		code        string
	}{
		{"empty", "", 400, "INVALID_SYNTAX"},
		{"missing", `{}`, 400, "INVALID_SYNTAX"},
		{"duplicate", strings.Replace(body, `"seq":"1"`, `"seq":"1","\u0073eq":"1"`, 1), 400, "INVALID_SYNTAX"},
		{"trailing", body + `{}`, 400, "INVALID_SYNTAX"},
		{"foreign-incarnation", strings.Replace(body, incarnation, subscription, 1), 409, "STALE_REVISION"},
		{"gap", strings.Replace(body, `"seq":"1"`, `"seq":"2"`, 1), 409, "CONFLICT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			releases := 0
			resolve := func(ctx context.Context, leaf *x509.Certificate) (usagehttp.Acquire, error) {
				acquire, _ := allow(ctx, leaf)
				return func(ctx context.Context) (usagehttp.Fence, error) {
					f, _ := acquire(ctx)
					f.Release = func() error { releases++; return nil }
					return f, nil
				}, nil
			}
			r := request()
			r.Body = io.NopCloser(strings.NewReader(tc.input))
			r.ContentLength = int64(len(tc.input))
			w := httptest.NewRecorder()
			usagehttp.New(unexpected(t), resolve).ServeHTTP(w, r)
			assertError(t, w, tc.status, tc.code)
			if releases != 1 {
				t.Fatalf("release count=%d", releases)
			}
		})
	}
}

func TestPgstoreChecksIndependentBinding(t *testing.T) {
	r := request()
	r.Body = io.NopCloser(strings.NewReader(strings.Replace(body, "alias", "other", 1)))
	w := httptest.NewRecorder()
	usagehttp.New(pgstore.New(nil), allow).ServeHTTP(w, r)
	assertError(t, w, 403, "SCOPE_DENIED")
}
