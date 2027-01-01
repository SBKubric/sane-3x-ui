package pgread_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
)

func newJSONFixture(t *testing.T) epFixture {
	t.Helper()
	f := newEpFixture(t)
	f.cfg.Representation = handoff.JSONRepresentation
	return f
}

func TestJSONEndpointInvalidConfigBeforeDB(t *testing.T) {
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
		{"other representation", func(c *pgread.EndpointConfig) { c.Representation = epReprText }},
		{"case variant representation", func(c *pgread.EndpointConfig) { c.Representation = "Managed-JSON-v1" }},
		{"padded representation", func(c *pgread.EndpointConfig) { c.Representation = " " + handoff.JSONRepresentation }},
		{"base64", func(c *pgread.EndpointConfig) { c.EncodeBase64 = true }},
		{"nil key", func(c *pgread.EndpointConfig) { c.Key = nil }},
		{"short key", func(c *pgread.EndpointConfig) { c.Key = c.Key[:31] }},
		{"zero key", func(c *pgread.EndpointConfig) { c.Key = make([]byte, 32) }},
		{"bad probe", func(c *pgread.EndpointConfig) { c.Probe = "a/b" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newJSONFixture(t)
			tc.mut(&f.cfg)
			h, err := pgread.NewJSONEndpoint(f.cfg)
			if h != nil || !errors.Is(err, feed.ErrUntrustedSnapshot) {
				t.Fatal("config not rejected")
			}
			if f.accesses.Load() != 0 || f.others.Load() != 0 {
				t.Fatal("dependency touched")
			}
		})
	}
	f := newJSONFixture(t)
	if h, err := pgread.NewJSONEndpoint(f.cfg); h == nil || err != nil || f.accesses.Load() != 0 {
		t.Fatal("valid config rejected or db touched at construction")
	}
}

func TestJSONEndpointReservedRepresentationRefusedByListEndpoint(t *testing.T) {
	f := newJSONFixture(t)
	if h, err := pgread.NewEndpoint(f.cfg); h != nil || !errors.Is(err, feed.ErrUntrustedSnapshot) {
		t.Fatal("list endpoint accepted reserved representation")
	}
	if f.accesses.Load() != 0 || f.others.Load() != 0 {
		t.Fatal("dependency touched")
	}
}

func TestJSONEndpointPathsAndMethods(t *testing.T) {
	cases := []struct {
		name, method, target string
		header               map[string]string
		status               int
		db                   bool
	}{
		{"valid path db outage", "GET", "/json/abc", nil, http.StatusServiceUnavailable, true},
		{"valid path query ignored", "GET", "/json/abc?subid=other&format=list", nil, http.StatusServiceUnavailable, true},
		{"sub path not served", "GET", "/sub/abc", nil, http.StatusNotFound, false},
		{"empty segment", "GET", "/json/", nil, http.StatusNotFound, false},
		{"no segment", "GET", "/json", nil, http.StatusNotFound, false},
		{"trailing slash", "GET", "/json/abc/", nil, http.StatusNotFound, false},
		{"nested", "GET", "/json/a/b", nil, http.StatusNotFound, false},
		{"upper prefix", "GET", "/JSON/abc", nil, http.StatusNotFound, false},
		{"double prefix", "GET", "/json/json/abc", nil, http.StatusNotFound, false},
		{"encoded slash", "GET", "/json/a%2Fb", nil, http.StatusNotFound, false},
		{"encoded backslash", "GET", "/json/a%5Cb", nil, http.StatusNotFound, false},
		{"encoded dot", "GET", "/json/%2e%2e", nil, http.StatusNotFound, false},
		{"dot dot", "GET", "/json/..", nil, http.StatusNotFound, false},
		{"semicolon", "GET", "/json/a;b", nil, http.StatusNotFound, false},
		{"empty with query fallback", "GET", "/json/?subid=abc", nil, http.StatusNotFound, false},
		{"empty with header fallback", "GET", "/json/", map[string]string{"X-Subid": "abc", "Authorization": "Bearer abc", "Accept": "application/json"}, http.StatusNotFound, false},
		{"wrong method valid path", "POST", "/json/abc", nil, http.StatusMethodNotAllowed, false},
		{"probe", "GET", "/json/" + epProbeText, nil, http.StatusUnauthorized, false},
		{"robot", "GET", "/json/@robot", nil, http.StatusUnauthorized, false},
		{"monitoring", "GET", "/json/@Monitoring", nil, http.StatusUnauthorized, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newJSONFixture(t)
			h, err := pgread.NewJSONEndpoint(f.cfg)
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
			for _, s := range []string{"abc", epProbeText, epKeyText, epReprText, handoff.JSONRepresentation} {
				if strings.Contains(out, s) {
					t.Fatal("response echoed input or secret")
				}
			}
		})
	}
}

func TestJSONEndpointListPathNotServedByJSONAndViceVersa(t *testing.T) {
	f := newJSONFixture(t)
	hj, err := pgread.NewJSONEndpoint(f.cfg)
	if err != nil {
		t.Fatal("setup")
	}
	if w := epServe(hj, httptest.NewRequest("GET", "/sub/abc", nil)); w.Code != http.StatusNotFound {
		t.Fatal("json endpoint served /sub")
	}
	g := newEpFixture(t)
	hl, err := pgread.NewEndpoint(g.cfg)
	if err != nil {
		t.Fatal("setup")
	}
	if w := epServe(hl, httptest.NewRequest("GET", "/json/abc", nil)); w.Code != http.StatusNotFound {
		t.Fatal("list endpoint served /json")
	}
	if f.accesses.Load() != 0 || g.accesses.Load() != 0 || f.others.Load() != 0 || g.others.Load() != 0 {
		t.Fatal("dependency touched")
	}
}

func TestJSONEndpointStalePathValue(t *testing.T) {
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
			f := newJSONFixture(t)
			h, err := pgread.NewJSONEndpoint(f.cfg)
			if err != nil {
				t.Fatal("setup")
			}
			r := httptest.NewRequest("GET", "/json/abc", nil)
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

func TestJSONEndpointDoesNotMutateRequest(t *testing.T) {
	f := newJSONFixture(t)
	h, err := pgread.NewJSONEndpoint(f.cfg)
	if err != nil {
		t.Fatal("setup")
	}
	r := httptest.NewRequest("GET", "/json/abc?q=1", nil)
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

func newJSONObsHandler(t *testing.T) (http.Handler, func() []epObs) {
	t.Helper()
	f := newJSONFixture(t)
	var mu sync.Mutex
	var seen []epObs
	db := sql.OpenDB(epObsConnector{&mu, &seen})
	t.Cleanup(func() { _ = db.Close() })
	f.cfg.DB = db
	h, err := pgread.NewJSONEndpoint(f.cfg)
	if err != nil {
		t.Fatal("setup")
	}
	return h, func() []epObs {
		mu.Lock()
		defer mu.Unlock()
		return append([]epObs(nil), seen...)
	}
}

func TestJSONEndpointDatabaseContextDeadline(t *testing.T) {
	t.Run("default request gets bounded deadline", func(t *testing.T) {
		h, get := newJSONObsHandler(t)
		r := httptest.NewRequest("GET", "/json/abc", nil)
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
		h, get := newJSONObsHandler(t)
		want := time.Now().Add(2 * time.Second)
		ctx, cancel := context.WithDeadline(context.Background(), want)
		defer cancel()
		r := httptest.NewRequest("GET", "/json/abc", nil).WithContext(ctx)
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
	})
	t.Run("already cancelled request makes no database call", func(t *testing.T) {
		h, get := newJSONObsHandler(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := httptest.NewRequest("GET", "/json/abc", nil).WithContext(ctx)
		epServe(h, r)
		if n := len(get()); n != 0 {
			t.Fatal("database reached for cancelled request")
		}
	})
}

func TestJSONEndpointNoFallbackToHeaderQueryOrCookie(t *testing.T) {
	f := newJSONFixture(t)
	h, err := pgread.NewJSONEndpoint(f.cfg)
	if err != nil {
		t.Fatal("setup")
	}
	r := httptest.NewRequest("GET", "/json/", nil)
	r.SetPathValue("subid", "abc")
	r.AddCookie(&http.Cookie{Name: "subid", Value: "abc"})
	r.Header.Set("X-Subid", "abc")
	r.Header.Set("Authorization", "Bearer abc")
	if w := epServe(h, r); w.Code != http.StatusNotFound {
		t.Fatal("unexpected status")
	}
	// Query or client headers never select another representation or path.
	r = httptest.NewRequest("GET", "/sub/abc?format=json&representation=managed-json-v1", nil)
	r.Header.Set("Accept", "application/json")
	r.Header.Set("X-Representation", handoff.JSONRepresentation)
	if w := epServe(h, r); w.Code != http.StatusNotFound {
		t.Fatal("unexpected status")
	}
	r = httptest.NewRequest("GET", "/x?subid=abc", nil)
	r.SetPathValue("subid", "abc")
	if w := epServe(h, r); w.Code != http.StatusNotFound {
		t.Fatal("unexpected status")
	}
	if f.accesses.Load() != 0 || f.others.Load() != 0 {
		t.Fatal("dependency touched")
	}
}
