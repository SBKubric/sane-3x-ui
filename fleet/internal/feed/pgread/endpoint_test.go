package pgread_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// epConnector fails every connection and counts each attempt.
type epConnector struct{ n *atomic.Int64 }

func (c epConnector) Connect(context.Context) (driver.Conn, error) {
	c.n.Add(1)
	return nil, errors.New("down")
}
func (epConnector) Driver() driver.Driver { return nil }

const (
	epKeyText   = "KKKKKKKKKKKKKKKKKKKKKKKKKKKKKKKK"
	epProbeText = "probe-seg-xyz"
	epReprText  = "repr-secret-xyz"
)

type epFixture struct {
	cfg      pgread.EndpointConfig
	accesses *atomic.Int64
	others   *atomic.Int64 // authorize/source/object calls
}

func newEpFixture(t *testing.T) epFixture {
	t.Helper()
	n, o := new(atomic.Int64), new(atomic.Int64)
	db := sql.OpenDB(epConnector{n})
	t.Cleanup(func() { _ = db.Close() })
	return epFixture{accesses: n, others: o, cfg: pgread.EndpointConfig{
		DB:  db,
		Key: []byte(epKeyText), Probe: epProbeText,
		Authorize: func(context.Context, catalog.Action, string) (catalog.Scope, error) {
			o.Add(1)
			return catalog.Scope{}, errors.New("no")
		},
		Source: func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
			o.Add(1)
			return handoff.OwnerView{}, pgusage.Coverage{}, errors.New("no")
		},
		Object: func(context.Context, *sql.Tx, handoff.PublicationKey, string) (pgread.Protected, error) {
			o.Add(1)
			return pgread.Protected{}, errors.New("no")
		},
		Now:            func() time.Time { return time.Unix(1700000000, 0) },
		Representation: epReprText,
	}}
}

func TestEndpointInvalidConfigBeforeDB(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*pgread.EndpointConfig)
	}{
		{"nil db", func(c *pgread.EndpointConfig) { c.DB = nil }},
		{"nil authorize", func(c *pgread.EndpointConfig) { c.Authorize = nil }},
		{"nil source", func(c *pgread.EndpointConfig) { c.Source = nil }},
		{"nil object", func(c *pgread.EndpointConfig) { c.Object = nil }},
		{"nil now", func(c *pgread.EndpointConfig) { c.Now = nil }},
		{"empty representation", func(c *pgread.EndpointConfig) { c.Representation = "" }},
		{"blank representation", func(c *pgread.EndpointConfig) { c.Representation = " \t" }},
		{"nul representation", func(c *pgread.EndpointConfig) { c.Representation = "a\x00b" }},
		{"bad utf8 representation", func(c *pgread.EndpointConfig) { c.Representation = "a\xffb" }},
		{"nil key", func(c *pgread.EndpointConfig) { c.Key = nil }},
		{"short key", func(c *pgread.EndpointConfig) { c.Key = c.Key[:31] }},
		{"zero key", func(c *pgread.EndpointConfig) { c.Key = make([]byte, 32) }},
		{"bad probe", func(c *pgread.EndpointConfig) { c.Probe = "a/b" }},
		{"dot probe", func(c *pgread.EndpointConfig) { c.Probe = ".." }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEpFixture(t)
			tc.mut(&f.cfg)
			h, err := pgread.NewEndpoint(f.cfg)
			if h != nil || !errors.Is(err, feed.ErrUntrustedSnapshot) {
				t.Fatal("config not rejected")
			}
			if f.accesses.Load() != 0 || f.others.Load() != 0 {
				t.Fatal("dependency touched")
			}
		})
	}
	for _, b64 := range []bool{false, true} {
		f := newEpFixture(t)
		f.cfg.EncodeBase64 = b64
		if h, err := pgread.NewEndpoint(f.cfg); h == nil || err != nil || f.accesses.Load() != 0 {
			t.Fatal("valid config rejected or db touched at construction")
		}
	}
}

func TestEndpointConfigRedacted(t *testing.T) {
	f := newEpFixture(t)
	key := f.cfg.Key
	for _, v := range []any{f.cfg, &f.cfg, []any{f.cfg}, struct{ C pgread.EndpointConfig }{f.cfg}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			out := fmt.Sprintf(verb, v)
			for _, secret := range []string{epKeyText, epProbeText, epReprText, fmt.Sprintf("%x", key)} {
				if strings.Contains(out, secret) {
					t.Fatalf("verb %s leaked", verb)
				}
			}
		}
	}
	if f.accesses.Load() != 0 {
		t.Fatal("formatting touched db")
	}
}

func epServe(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestEndpointPathsAndMethods(t *testing.T) {
	cases := []struct {
		name, method, target string
		header               map[string]string
		status               int
		db                   bool // whether DB access is expected
	}{
		{"valid path db outage", "GET", "/sub/abc", nil, http.StatusServiceUnavailable, true},
		{"valid path query ignored", "GET", "/sub/abc?subid=other", nil, http.StatusServiceUnavailable, true},
		{"empty segment", "GET", "/sub/", nil, http.StatusNotFound, false},
		{"no segment", "GET", "/sub", nil, http.StatusNotFound, false},
		{"trailing slash", "GET", "/sub/abc/", nil, http.StatusNotFound, false},
		{"nested", "GET", "/sub/a/b", nil, http.StatusNotFound, false},
		{"other prefix", "GET", "/other/abc", nil, http.StatusNotFound, false},
		{"upper prefix", "GET", "/SUB/abc", nil, http.StatusNotFound, false},
		{"encoded slash", "GET", "/sub/a%2Fb", nil, http.StatusNotFound, false},
		{"encoded backslash", "GET", "/sub/a%5Cb", nil, http.StatusNotFound, false},
		{"encoded dot", "GET", "/sub/%2e%2e", nil, http.StatusNotFound, false},
		{"dot dot", "GET", "/sub/..", nil, http.StatusNotFound, false},
		{"semicolon", "GET", "/sub/a;b", nil, http.StatusNotFound, false},
		{"empty with query fallback", "GET", "/sub/?subid=abc", nil, http.StatusNotFound, false},
		{"empty with header fallback", "GET", "/sub/", map[string]string{"X-Subid": "abc", "Authorization": "Bearer abc"}, http.StatusNotFound, false},
		{"wrong method valid path", "POST", "/sub/abc", nil, http.StatusMethodNotAllowed, false},
		{"wrong method bad path", "POST", "/sub/", nil, http.StatusNotFound, false},
		{"probe", "GET", "/sub/" + epProbeText, nil, http.StatusUnauthorized, false},
		{"robot", "GET", "/sub/@robot", nil, http.StatusUnauthorized, false},
		{"monitoring", "GET", "/sub/@Monitoring", nil, http.StatusUnauthorized, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEpFixture(t)
			h, err := pgread.NewEndpoint(f.cfg)
			if err != nil {
				t.Fatal("setup")
			}
			r := httptest.NewRequest(tc.method, tc.target, nil)
			for k, v := range tc.header {
				r.Header.Set(k, v)
			}
			w := epServe(h, r)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d", w.Code, tc.status)
			}
			if (f.accesses.Load() > 0) != tc.db {
				t.Fatal("unexpected db access pattern")
			}
			if f.others.Load() != 0 {
				t.Fatal("source, object or authorize reached")
			}
			if w.Header().Get("Location") != "" || w.Header().Get("Cache-Control") == "" {
				t.Fatal("redirect or missing cache control")
			}
			if tc.status == http.StatusMethodNotAllowed && w.Header().Get("Allow") != http.MethodGet {
				t.Fatal("allow header")
			}
			out := w.Body.String() + fmt.Sprint(w.Header())
			for _, s := range []string{"abc", epProbeText, epKeyText, epReprText} {
				if strings.Contains(out, s) {
					t.Fatal("response echoed input or secret")
				}
			}
		})
	}
}

func TestEndpointStalePathValueRejectedBeforeDB(t *testing.T) {
	cases := []struct {
		name, preset string
		status       int
		db           bool
	}{
		{"differs", "other", http.StatusUnauthorized, false},
		{"differs case", "ABC", http.StatusUnauthorized, false},
		{"differs probe", epProbeText, http.StatusUnauthorized, false},
		{"empty preset ignored", "", http.StatusServiceUnavailable, true},
		{"equal preset accepted", "abc", http.StatusServiceUnavailable, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEpFixture(t)
			h, err := pgread.NewEndpoint(f.cfg)
			if err != nil {
				t.Fatal("setup")
			}
			r := httptest.NewRequest("GET", "/sub/abc", nil)
			r.SetPathValue("subid", tc.preset)
			w := epServe(h, r)
			if w.Code != tc.status || (f.accesses.Load() > 0) != tc.db || f.others.Load() != 0 {
				t.Fatal("unexpected outcome")
			}
			if r.PathValue("subid") != tc.preset {
				t.Fatal("original request mutated")
			}
		})
	}
}

func TestEndpointDoesNotMutateRequest(t *testing.T) {
	f := newEpFixture(t)
	h, err := pgread.NewEndpoint(f.cfg)
	if err != nil {
		t.Fatal("setup")
	}
	r := httptest.NewRequest("GET", "/sub/abc?q=1", nil)
	r.Header.Set("X-Test", "v")
	ctx, uri, path, raw, q := r.Context(), r.RequestURI, r.URL.Path, r.URL.RawQuery, r.URL.String()
	if w := epServe(h, r); w.Code != http.StatusServiceUnavailable || f.accesses.Load() == 0 {
		t.Fatal("unexpected outcome")
	}
	if r.PathValue("subid") != "" || r.Context() != ctx || r.RequestURI != uri || r.URL.Path != path ||
		r.URL.RawQuery != raw || r.URL.String() != q || r.Header.Get("X-Test") != "v" {
		t.Fatal("request mutated")
	}
}

// epObs records what the DB connector saw in the context of each Connect.
type epObs struct {
	has       bool
	remaining time.Duration
	deadline  time.Time
	cancelled bool
}

type epObsConnector struct {
	mu   *sync.Mutex
	seen *[]epObs
}

func (c epObsConnector) Connect(ctx context.Context) (driver.Conn, error) {
	dl, ok := ctx.Deadline()
	o := epObs{has: ok, deadline: dl, cancelled: ctx.Err() != nil}
	if ok {
		o.remaining = time.Until(dl)
	}
	c.mu.Lock()
	*c.seen = append(*c.seen, o)
	c.mu.Unlock()
	return nil, errors.New("down")
}
func (epObsConnector) Driver() driver.Driver { return nil }

func newEpObsHandler(t *testing.T) (http.Handler, func() []epObs) {
	t.Helper()
	f := newEpFixture(t)
	var mu sync.Mutex
	var seen []epObs
	db := sql.OpenDB(epObsConnector{&mu, &seen})
	t.Cleanup(func() { _ = db.Close() })
	f.cfg.DB = db
	h, err := pgread.NewEndpoint(f.cfg)
	if err != nil {
		t.Fatal("setup")
	}
	return h, func() []epObs {
		mu.Lock()
		defer mu.Unlock()
		return append([]epObs(nil), seen...)
	}
}

func TestEndpointDatabaseContextDeadline(t *testing.T) {
	t.Run("default request gets bounded deadline", func(t *testing.T) {
		h, get := newEpObsHandler(t)
		r := httptest.NewRequest("GET", "/sub/abc", nil)
		if _, ok := r.Context().Deadline(); ok {
			t.Fatal("precondition: request has deadline")
		}
		ctx := r.Context()
		if w := epServe(h, r); w.Code != http.StatusServiceUnavailable {
			t.Fatal("unexpected status")
		}
		seen := get()
		if len(seen) == 0 {
			t.Fatal("database not reached")
		}
		for _, o := range seen {
			if !o.has || o.deadline.IsZero() || o.remaining > 5*time.Second || o.cancelled {
				t.Fatal("database context not bounded by a default deadline")
			}
		}
		if r.Context() != ctx {
			t.Fatal("request mutated")
		}
		if _, ok := r.Context().Deadline(); ok {
			t.Fatal("request context gained a deadline")
		}
	})
	t.Run("earlier caller deadline preserved", func(t *testing.T) {
		h, get := newEpObsHandler(t)
		want := time.Now().Add(2 * time.Second)
		ctx, cancel := context.WithDeadline(context.Background(), want)
		defer cancel()
		r := httptest.NewRequest("GET", "/sub/abc", nil).WithContext(ctx)
		if w := epServe(h, r); w.Code != http.StatusServiceUnavailable {
			t.Fatal("unexpected status")
		}
		seen := get()
		if len(seen) == 0 {
			t.Fatal("database not reached")
		}
		for _, o := range seen {
			if !o.has || !o.deadline.Equal(want) {
				t.Fatal("caller deadline not preserved")
			}
		}
		if dl, ok := r.Context().Deadline(); !ok || !dl.Equal(want) || r.Context() != ctx {
			t.Fatal("request mutated")
		}
	})
	t.Run("already cancelled request makes no database call", func(t *testing.T) {
		h, get := newEpObsHandler(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := httptest.NewRequest("GET", "/sub/abc", nil).WithContext(ctx)
		epServe(h, r)
		if n := len(get()); n != 0 {
			t.Fatal("database reached for cancelled request")
		}
		if r.Context() != ctx || r.Context().Err() == nil {
			t.Fatal("request mutated")
		}
	})
}

func TestEndpointNoFallbackToHeaderQueryOrCookie(t *testing.T) {
	f := newEpFixture(t)
	h, err := pgread.NewEndpoint(f.cfg)
	if err != nil {
		t.Fatal("setup")
	}
	// A pre-set path value for a path that fails validation must never be used.
	r := httptest.NewRequest("GET", "/sub/", nil)
	r.SetPathValue("subid", "abc")
	r.AddCookie(&http.Cookie{Name: "subid", Value: "abc"})
	r.Header.Set("X-Subid", "abc")
	r.Header.Set("Authorization", "Bearer abc")
	if w := epServe(h, r); w.Code != http.StatusNotFound {
		t.Fatal("unexpected status")
	}
	// Non-/sub targets are 404 even with a valid-looking segment elsewhere.
	r = httptest.NewRequest("GET", "/x?subid=abc", nil)
	r.SetPathValue("subid", "abc")
	if w := epServe(h, r); w.Code != http.StatusNotFound {
		t.Fatal("unexpected status")
	}
	if f.accesses.Load() != 0 || f.others.Load() != 0 {
		t.Fatal("dependency touched")
	}
}
