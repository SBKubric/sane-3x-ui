// Package delivery is the internal E08 HTTP boundary. It neither registers
// routes nor implements authentication, publication, or a client serializer.
package delivery

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

// Authenticator verifies the existing request credential and resolves its
// current canonical bearer scope independently of the snapshot and owner view.
// Every call must check current authority for the same credential in the
// request without mutating the request or reusing its earlier auth result.
// A known invalid/expired/revoked credential is feed.ErrUnauthenticated (or
// CredentialCurrent=false with no error). An inability to verify authority is
// not evidence of an invalid credential. No raw bearer is returned.
type Authenticator interface {
	Authenticate(*http.Request) (feed.Caller, error)
}

// ReadKey comes only from authentication and server-side selection policy.
// It scopes protected reads, not public lookups or permission to serve a hit.
type ReadKey struct {
	AccountID, SubscriptionID, BearerRevision, Representation string
}

// SnapshotSource supplies one shape-validated, immutable view of the exact
// acknowledged owner publication for the key. It must attest provenance, not
// just parse bytes or match root fields. Its success is not a freshness proof.
type SnapshotSource interface {
	Snapshot(context.Context, ReadKey) (feed.Snapshot, error)
}

// AuthoritySource supplies an independent, consistent, immutable per-read
// view. Receipt and current entitlement, watermark, profiles, ref bindings and
// probe evidence must come from their owners, never from the snapshot or a prior
// HTTP response. Caller and Context.Now are supplied separately by this handler.
type AuthoritySource interface {
	Authority(context.Context, ReadKey) (feed.Authority, error)
}

// RenderKey is protected in-process data, never a response or authority on its
// own. Equal revisions on different scopes are not interchangeable.
type RenderKey struct {
	Scope                                        feed.Scope
	ConfigRef, PublicEntryRef, PublishedRevision string
	ConfigFence                                  feed.Fence
}

// ResolvedEntry carries the binding obtained from the resolver's independent
// protected lookup, not a copy of the input key. ClientEntry is only the
// representation's allowed client material; never a config blob or metadata
// containing protected lookup keys, digests, credentials or internal endpoints.
type ResolvedEntry struct {
	Key         RenderKey
	ClientEntry string
}

// ErrFragmentMissing denotes a confirmed local miss for exactly the requested
// RenderKey. It is not a general availability error.
var ErrFragmentMissing = errors.New("protected fragment missing")

// Resolver binds scoped, already provisioned content to the selected config
// fence and verified public EDGE publication. It cannot issue, probe, fan out
// to nodes or fall back to another edge, config, or scope. Only an exact
// ErrFragmentMissing with a zero ResolvedEntry permits omitting that entry;
// all other errors or invalid results reject the response.
type Resolver interface {
	Resolve(context.Context, RenderKey) (ResolvedEntry, error)
}

// Formatted is a complete client response for the existing representation, not
// a wire DTO. There is deliberately no arbitrary response-header map.
type Formatted struct {
	Body, SubscriptionUserinfo, ContentType string
}

// Formatter receives only the one owner aggregate and ordered client fragments,
// never protected keys, credentials, the request, or a ResponseWriter. An
// implementation must emit every fragment in the selected representation and
// own the compatibility policy for unknown/deferred owner header values.
type Formatter interface {
	Format(context.Context, feed.Header, []string) (Formatted, error)
}

// Config describes one server-selected VLESS subscription representation, not
// an AWG/WG export. Now is an independent trusted clock. The supplied adapters
// must be safe for concurrent requests and must not log protected material or
// mutate returned owner views.
type Config struct {
	Authenticator Authenticator
	Snapshot      SnapshotSource
	Authority     AuthoritySource
	Resolver      Resolver
	Formatter     Formatter
	Query         feed.Query
	Now           func() time.Time
}

// New makes an unmounted handler. The caller owns integration with any legacy
// route and public credential transport.
func New(c Config) http.Handler {
	c.Query.Protocols = slices.Clone(c.Query.Protocols)
	return handler{c}
}

type handler struct{ config Config }

const aggregateHeader = "Subscription-Userinfo"

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Del(aggregateHeader)
	c := h.config
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	caller, err := h.authenticate(r)
	if err != nil {
		writeFailure(w, err)
		return
	}
	if c.Query.Representation == "" || len(c.Query.Protocols) != 1 || c.Query.Protocols[0] != "VLESS" {
		writeFailure(w, feed.ErrUntrustedSnapshot)
		return
	}
	if c.Snapshot == nil || c.Authority == nil || c.Resolver == nil || c.Formatter == nil || c.Now == nil {
		writeFailure(w, feed.ErrUntrustedSnapshot)
		return
	}

	ctx := r.Context()
	key := ReadKey{AccountID: caller.AccountID, SubscriptionID: caller.SubscriptionID,
		BearerRevision: caller.BearerRevision, Representation: c.Query.Representation}
	authority, err := c.Authority.Authority(ctx, key)
	if err != nil || authority.Receipt == nil {
		writeFailure(w, feed.ErrUntrustedSnapshot)
		return
	}
	snapshot, err := c.Snapshot.Snapshot(ctx, key)
	if err != nil {
		writeFailure(w, feed.ErrUntrustedSnapshot)
		return
	}
	authority.Caller, authority.Context.Now = &caller, c.Now()
	projection, err := feed.Project(snapshot, authority, c.Query)
	if err != nil {
		writeFailure(w, err)
		return
	}

	entries := make([]string, 0, len(projection.Entries))
	for _, entry := range projection.Entries {
		configRef, edgeRef, published := entry.ProtectedRefs()
		lookup := RenderKey{Scope: entry.Scope, ConfigRef: configRef, PublicEntryRef: edgeRef,
			PublishedRevision: published, ConfigFence: authority.Bindings[configRef].Fence}
		resolved, err := c.Resolver.Resolve(ctx, lookup)
		if err == ErrFragmentMissing && resolved == (ResolvedEntry{}) {
			continue
		}
		if err != nil || resolved.Key != lookup || strings.TrimSpace(resolved.ClientEntry) == "" {
			writeFailure(w, feed.ErrUnavailable)
			return
		}
		entries = append(entries, resolved.ClientEntry)
	}
	if len(entries) == 0 {
		writeFailure(w, feed.ErrUnavailable)
		return
	}
	formatted, err := c.Formatter.Format(ctx, projection.Header, entries)
	if err != nil || !formatted.usable() {
		writeFailure(w, feed.ErrUnavailable)
		return
	}
	// An unchanged clock is not evidence that a bearer survived revocation.
	// Recheck the request credential and ensure it still binds this read.
	confirmed, err := h.authenticate(r)
	if err != nil {
		writeFailure(w, err)
		return
	}
	if confirmed.AccountID != caller.AccountID || confirmed.SubscriptionID != caller.SubscriptionID {
		writeFailure(w, feed.ErrScopeDenied)
		return
	}
	if confirmed != caller {
		writeFailure(w, feed.ErrUntrustedSnapshot)
		return
	}
	// Sample after reauthentication as it can itself cross a cutoff. Reuse
	// Project and the same immutable view; never renew or re-render a subset.
	now := c.Now()
	if now.Before(authority.Context.Now) {
		writeFailure(w, feed.ErrUntrustedSnapshot)
		return
	}
	authority.Caller, authority.Context.Now = &confirmed, now
	current, err := feed.Project(snapshot, authority, c.Query)
	if err != nil {
		writeFailure(w, err)
		return
	}
	if !slices.Equal(projection.Entries, current.Entries) {
		writeFailure(w, feed.ErrUntrustedSnapshot)
		return
	}

	w.Header().Set("Content-Type", formatted.ContentType)
	w.Header().Set(aggregateHeader, formatted.SubscriptionUserinfo)
	w.Header().Add("Vary", "User-Agent")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, formatted.Body)
}

func (h handler) authenticate(r *http.Request) (feed.Caller, error) {
	if h.config.Authenticator == nil {
		return feed.Caller{}, feed.ErrUntrustedSnapshot
	}
	caller, err := h.config.Authenticator.Authenticate(r)
	switch {
	case errors.Is(err, feed.ErrUnauthenticated):
		return feed.Caller{}, feed.ErrUnauthenticated
	case errors.Is(err, feed.ErrScopeDenied):
		return feed.Caller{}, feed.ErrScopeDenied
	case err != nil:
		return feed.Caller{}, feed.ErrUntrustedSnapshot
	case !caller.CredentialCurrent:
		return feed.Caller{}, feed.ErrUnauthenticated
	case caller.Kind != "FEED_BEARER":
		return feed.Caller{}, feed.ErrScopeDenied
	case caller.AccountID == "" || caller.SubscriptionID == "" || caller.BearerRevision == "":
		return feed.Caller{}, feed.ErrUntrustedSnapshot
	default:
		return caller, nil
	}
}

func (f Formatted) usable() bool {
	if strings.TrimSpace(f.Body) == "" || !headerValue(f.SubscriptionUserinfo) || !headerValue(f.ContentType) {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(f.ContentType)
	return err == nil && strings.Contains(mediaType, "/")
}

func headerValue(value string) bool {
	if strings.TrimSpace(value) == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < ' ' || value[i] > '~' {
			return false
		}
	}
	return true
}

// Use only fixed C0 error decisions. No underlying adapter data reaches HTTP.
func writeFailure(w http.ResponseWriter, err error) {
	status, body := http.StatusServiceUnavailable, `{"code":"UNTRUSTED_SNAPSHOT","message":"Subscription unavailable","retryable":true}`
	switch err {
	case feed.ErrUnauthenticated:
		status, body = http.StatusUnauthorized, `{"code":"UNAUTHENTICATED","message":"Access denied","retryable":false}`
	case feed.ErrScopeDenied:
		status, body = http.StatusForbidden, `{"code":"SCOPE_DENIED","message":"Access denied","retryable":false}`
	case feed.ErrUnavailable:
		body = `{"code":"UNAVAILABLE","message":"Subscription unavailable","retryable":true}`
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
