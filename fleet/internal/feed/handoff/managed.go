package handoff

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

// LoadRecords returns one immutable set of records for one request from a
// trusted current owner transaction. It is called only after authentication.
type LoadRecords func(context.Context, delivery.ReadKey) (Records, error)

// ManagedConfig is server-owned. Authenticator must resolve the existing
// credential from the full request, including its original path.
type ManagedConfig struct {
	Authenticator delivery.Authenticator
	Load          LoadRecords
	Query         feed.Query
	Now           func() time.Time
	EncodeBase64  bool
}

// NewManaged makes an unmounted standalone handler for /sub/<one segment>.
// It keeps no state between requests and never redirects or echoes the path.
func NewManaged(c ManagedConfig) http.Handler {
	c.Query.Protocols = slices.Clone(c.Query.Protocols)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !managedPath(r) {
			w.Header().Set("Cache-Control", "no-store, private")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		read := &managedRead{load: c.Load}
		New(Config{
			Authenticator: c.Authenticator, Owner: read, Publication: read, Fragments: read,
			Query: c.Query, Now: c.Now, EncodeBase64: c.EncodeBase64,
		}).ServeHTTP(w, r)
	})
}

// managedPath accepts exactly /sub/<nonempty segment>. Both the decoded and
// the raw forms are checked; the request is never modified.
func managedPath(r *http.Request) bool {
	u := r.URL
	if u == nil {
		return false
	}
	seg, ok := strings.CutPrefix(u.Path, "/sub/")
	if !ok || !safeSegment(seg) {
		return false
	}
	raw := u.EscapedPath()
	rawSeg, ok := strings.CutPrefix(raw, "/sub/")
	if !ok || rawSeg == "" || strings.Contains(rawSeg, "/") {
		return false
	}
	lower := strings.ToLower(rawSeg)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%2e") ||
		strings.Contains(rawSeg, "\\") || strings.Contains(rawSeg, ";") {
		return false
	}
	if r.RequestURI != "" {
		target, _, _ := strings.Cut(r.RequestURI, "?")
		if strings.HasPrefix(target, "/") && (!strings.HasPrefix(target, "/sub/") ||
			strings.Contains(target[len("/sub/"):], "/")) {
			return false
		}
	}
	return true
}

func safeSegment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < ' ' || s[i] == 0x7f {
			return false
		}
	}
	return true
}

// managedRead is a per-request adapter over exactly one ReadSet.
type managedRead struct {
	load LoadRecords
	used bool
	set  *ReadSet
}

func (m *managedRead) ReadOwner(ctx context.Context, key delivery.ReadKey) (OwnerView, error) {
	if m.load == nil || m.used {
		return OwnerView{}, feed.ErrUntrustedSnapshot
	}
	m.used = true
	records, err := m.load(ctx, key)
	if err != nil {
		return OwnerView{}, feed.ErrUntrustedSnapshot
	}
	set, err := NewReadSet(records)
	if err != nil {
		return OwnerView{}, feed.ErrUntrustedSnapshot
	}
	m.set = set
	return set.ReadOwner(ctx, key)
}

func (m *managedRead) ReadAcknowledged(ctx context.Context, key PublicationKey) (Publication, error) {
	if m.set == nil {
		return Publication{}, feed.ErrUntrustedSnapshot
	}
	return m.set.ReadAcknowledged(ctx, key)
}

func (m *managedRead) ReadVerified(ctx context.Context, key FragmentKey) (Fragment, error) {
	if m.set == nil {
		return Fragment{}, feed.ErrUntrustedSnapshot
	}
	return m.set.ReadVerified(ctx, key)
}
