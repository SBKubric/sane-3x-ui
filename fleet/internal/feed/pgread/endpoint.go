package pgread

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/bearer"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

// EndpointConfig is trusted, server-only configuration for NewEndpoint. It
// holds secrets (Key, Probe) and redacts under every fmt verb.
type EndpointConfig struct {
	DB             *sql.DB
	Key            []byte
	Probe          string
	Authorize      catalog.Authorize
	Source         CurrentOwner
	Object         ObjectReader
	Now            func() time.Time
	Representation string
	EncodeBase64   bool
}

// Format redacts the configuration under every fmt verb.
func (EndpointConfig) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[REDACTED]")) }

// NewEndpoint builds an unmounted, opt-in handler for exactly /sub/<segment>.
// It registers no listener or route and uses no ServeMux (which would redirect
// noncanonical paths). Every invalid input is validated before any database
// access and returns nil and feed.ErrUntrustedSnapshot.
//
// Authentication runs per request, after the managed path check, against the
// latest PostgreSQL state using the exact decoded segment. There is no header,
// query or cookie fallback. Origin validation, rate limiting, access-log
// suppression, TLS, primary-DB choice, catalog scope and the authoritative
// source and object retrieval remain integration obligations.
func NewEndpoint(c EndpointConfig) (http.Handler, error) {
	if c.Representation == handoff.JSONRepresentation {
		return nil, feed.ErrUntrustedSnapshot
	}
	return newEndpoint(c, "/sub/", handoff.NewManaged)
}

// NewJSONEndpoint builds an unmounted, opt-in handler for exactly
// /json/<segment>. It requires the reserved JSON representation and no base64
// encoding; otherwise it returns nil and feed.ErrUntrustedSnapshot.
func NewJSONEndpoint(c EndpointConfig) (http.Handler, error) {
	if c.Representation != handoff.JSONRepresentation || c.EncodeBase64 {
		return nil, feed.ErrUntrustedSnapshot
	}
	return newEndpoint(c, "/json/", handoff.NewManagedJSON)
}

func newEndpoint(c EndpointConfig, prefix string, build func(handoff.ManagedConfig) http.Handler) (http.Handler, error) {
	if c.DB == nil || c.Authorize == nil || c.Source == nil || c.Object == nil || c.Now == nil ||
		!validText(c.Representation) {
		return nil, feed.ErrUntrustedSnapshot
	}
	auth, err := bearer.New(c.Key, c.Probe, bearer.Postgres(c.DB))
	if err != nil {
		return nil, feed.ErrUntrustedSnapshot
	}
	store := catalog.New(c.DB, c.Authorize)
	load := New(c.DB, CatalogOwner(c.Source, store, c.Now), c.Object)
	managed := build(handoff.ManagedConfig{
		Authenticator: pathAuthenticator{inner: auth, prefix: prefix},
		Load:          load,
		Query:         feed.Query{Representation: c.Representation, Protocols: []string{"VLESS"}},
		Now:           c.Now,
		EncodeBase64:  c.EncodeBase64,
	})
	return budgetHandler{next: managed}, nil
}

// requestBudget is the fixed server-side context budget covering both
// credential checks and the whole loader.
const requestBudget = 5 * time.Second

// budgetHandler bounds the request context before the managed handler runs.
// context.WithTimeout on r.Context() preserves any earlier caller deadline and
// cancellation. The original request is not mutated (r.WithContext copies it).
type budgetHandler struct{ next http.Handler }

func (h budgetHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), requestBudget)
	defer cancel()
	h.next.ServeHTTP(w, r.WithContext(ctx))
}

// pathAuthenticator derives the segment from the exact decoded path. It is
// called only after the managed path was validated.
type pathAuthenticator struct {
	inner  *bearer.Authenticator
	prefix string
}

var _ delivery.Authenticator = pathAuthenticator{}

func (p pathAuthenticator) Authenticate(r *http.Request) (feed.Caller, error) {
	if r == nil || r.URL == nil {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	if p.prefix != "/sub/" && p.prefix != "/json/" {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	seg, ok := strings.CutPrefix(r.URL.Path, p.prefix)
	if !ok {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	if pv := r.PathValue("subid"); pv != "" && pv != seg {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	clone := r.Clone(r.Context())
	clone.SetPathValue("subid", seg)
	return p.inner.Authenticate(clone)
}
