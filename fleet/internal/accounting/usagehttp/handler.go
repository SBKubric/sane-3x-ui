// Package usagehttp serves the CE usage batch endpoint, without registering it.
package usagehttp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagewire"
)

const (
	path    = "/agent/v1/usage/batch"
	maxBody = 1 << 20
)

// ErrUnauthenticated indicates an unknown, invalid or revoked credential.
var ErrUnauthenticated = errors.New("UNAUTHENTICATED")

// ResolveREAL authenticates the verified TLS leaf and checks active assigned
// REAL membership before reading the body. Bind the returned Acquire to this
// exact credential and issuer, not to the node's latest assignment.
type ResolveREAL func(context.Context, *x509.Certificate) (Acquire, error)

// Acquire rechecks that binding after the bounded read and holds authority
// through Release. An error must leave no resources held.
type Acquire func(context.Context) (Fence, error)

// Fence pins the independently resolved issuer, credential bindings, epochs
// and policy. Verify must check client-boundary evidence, sample time and
// entitlement (including absolute expiry) for every event, including replay.
// Scope and batch are read-only. Release runs once after a successful Acquire,
// even on rejection. A release failure makes the result uncertain.
type Fence struct {
	Scope   pgstore.UsageScope
	Verify  func(context.Context, accounting.Batch) error
	Release func() error
}

// New returns the unregistered POST /agent/v1/usage/batch handler.
func New(store usagewire.Store, resolve ResolveREAL) http.Handler {
	// A typed nil in an interface is not a usable dependency.
	switch v := reflect.ValueOf(store); v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		if v.IsNil() {
			store = nil
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		ack, err := receive(w, r, store, resolve)
		if err != nil {
			deny(w, err)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(ack)
	})
}

func deny(w http.ResponseWriter, err error) {
	status, code := http.StatusServiceUnavailable, "UNAVAILABLE"
	switch {
	case errors.Is(err, ErrUnauthenticated):
		status, code = http.StatusUnauthorized, "UNAUTHENTICATED"
	case errors.Is(err, accounting.ErrScope):
		status, code = http.StatusForbidden, "SCOPE_DENIED"
	case errors.Is(err, accounting.ErrInvalid):
		status, code = http.StatusBadRequest, "INVALID_SYNTAX"
	case errors.Is(err, accounting.ErrStale):
		status, code = http.StatusConflict, "STALE_REVISION"
	case errors.Is(err, accounting.ErrConflict):
		status, code = http.StatusConflict, "CONFLICT"
	case errors.Is(err, accounting.ErrIdempotency):
		status, code = http.StatusConflict, "IDEMPOTENCY_CONFLICT"
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	}{code, http.StatusText(status), status == http.StatusServiceUnavailable})
}

// TLS verification happened at handshake, possibly on an earlier request.
func verifiedPeer(state *tls.ConnectionState, now time.Time) (*x509.Certificate, time.Time) {
	if state == nil || !state.HandshakeComplete || state.Version != tls.VersionTLS13 ||
		len(state.PeerCertificates) == 0 || len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) == 0 {
		return nil, time.Time{}
	}
	chain := state.VerifiedChains[0]
	var expiry time.Time
	for _, cert := range chain {
		if cert == nil || len(cert.Raw) == 0 || cert.NotBefore.IsZero() || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
			return nil, time.Time{}
		}
		if expiry.IsZero() || cert.NotAfter.Before(expiry) {
			expiry = cert.NotAfter
		}
	}
	if !chain[0].Equal(state.PeerCertificates[0]) {
		return nil, time.Time{}
	}
	return chain[0], expiry
}

func receive(w http.ResponseWriter, r *http.Request, store usagewire.Store, resolve ResolveREAL) ([]byte, error) {
	if r.Method != http.MethodPost || r.RequestURI != path || r.URL == nil ||
		r.URL.IsAbs() || r.URL.Path != path || r.URL.EscapedPath() != path || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return nil, accounting.ErrInvalid
	}
	if store == nil || resolve == nil {
		return nil, accounting.ErrUnavailable
	}
	now := time.Now()
	leaf, expiry := verifiedPeer(r.TLS, now)
	if leaf == nil {
		return nil, ErrUnauthenticated
	}
	end := now.Add(5 * time.Second)
	if expiry.Before(end) {
		end = expiry
	}
	ctx, cancel := context.WithDeadline(r.Context(), end)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if expired(ctx) {
		return nil, accounting.ErrUnavailable
	}
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, accounting.ErrUnavailable
	}
	if err := rc.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, accounting.ErrUnavailable
	}
	acquire, err := resolve(ctx, leaf)
	if err != nil {
		return nil, err
	}
	if expired(ctx) || acquire == nil {
		return nil, accounting.ErrUnavailable
	}
	body, err := readBatch(ctx, w, r)
	if err != nil {
		return nil, err
	}
	return applyFenced(ctx, store, acquire, body)
}

func readBatch(ctx context.Context, w http.ResponseWriter, r *http.Request) ([]byte, error) {
	types := r.Header.Values("Content-Type")
	_, encoded := r.Header["Content-Encoding"]
	if len(types) != 1 || !strings.EqualFold(types[0], "application/json") ||
		encoded || len(r.Trailer) != 0 || r.Body == nil || r.ContentLength > maxBody {
		return nil, accounting.ErrInvalid
	}
	// Read the original request to EOF: undeclared trailers may appear only then.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if expired(ctx) {
		return nil, accounting.ErrUnavailable
	}
	if err != nil || len(r.Trailer) != 0 || (r.ContentLength >= 0 && r.ContentLength != int64(len(body))) {
		return nil, accounting.ErrInvalid
	}
	return body, nil
}

func applyFenced(ctx context.Context, store usagewire.Store, acquire Acquire, body []byte) (ack []byte, err error) {
	fence, err := acquire(ctx)
	if err != nil {
		return nil, err
	}
	if fence.Release == nil {
		return nil, accounting.ErrUnavailable
	}
	defer func() {
		if fence.Release() != nil || expired(ctx) {
			ack, err = nil, accounting.ErrUnavailable
		}
	}()
	if expired(ctx) || fence.Verify == nil {
		return nil, accounting.ErrUnavailable
	}
	return usagewire.Apply(ctx, checked{store, fence.Verify}, fence.Scope, body)
}

// Check the instant as well as cancellation: the timer may not have run yet.
func expired(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || !ok || !time.Now().Before(deadline)
}

// Check the actual decoded events under the fence, without parsing a second
// representation of the request or changing the persistence contract.
type checked struct {
	store  usagewire.Store
	verify func(context.Context, accounting.Batch) error
}

func (c checked) ApplyUsage(ctx context.Context, scope pgstore.UsageScope, batch accounting.Batch) (uint64, error) {
	if expired(ctx) {
		return 0, accounting.ErrUnavailable
	}
	if err := c.verify(ctx, batch); err != nil {
		return 0, err
	}
	if expired(ctx) {
		return 0, accounting.ErrUnavailable
	}
	return c.store.ApplyUsage(ctx, scope, batch)
}
