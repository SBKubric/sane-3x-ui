package delivery_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

const (
	representation = "fixture-cf-v1"
	userinfo       = "upload=0; download=17; total=0; expire=0"
)

type fixture struct {
	Wire     map[string]string
	Bindings map[string]feed.Binding `json:"configBindings"`
	Feed     struct {
		Owner struct {
			feed.Receipt
			Entitlement feed.Entitlement
		}
		Caller   feed.Caller
		Profiles map[string]feed.Profile
		Context  struct {
			feed.ReadContext
			SourceTrusted bool
			Protocols     []string
		}
	}
}

func readFixture(t *testing.T, name string) (feed.Snapshot, fixture) {
	t.Helper()
	var s feed.Snapshot
	var f fixture
	raw, err := os.ReadFile("../testdata/cf-feed.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(f.Wire[name]), &s); err != nil {
		t.Fatal(err)
	}
	f.Feed.Owner.Representation = representation
	return s, f
}

type harness struct {
	config delivery.Config
	s      feed.Snapshot
	a      feed.Authority
	caller feed.Caller
	now    time.Time
	issued map[string]delivery.ResolvedEntry
	key    delivery.ReadKey
	calls  []string
}

func setup(t *testing.T) *harness {
	t.Helper()
	s, f := readFixture(t, "all-available")
	if !f.Feed.Context.SourceTrusted {
		t.Fatal("base fixture lacks trusted owner evidence")
	}
	h := &harness{s: s, caller: f.Feed.Caller, now: f.Feed.Context.Now,
		a: feed.Authority{Receipt: &f.Feed.Owner.Receipt, Entitlement: f.Feed.Owner.Entitlement,
			Context: f.Feed.Context.ReadContext, Profiles: map[string]feed.Profile{}, Bindings: f.Bindings},
		issued: map[string]delivery.ResolvedEntry{},
	}
	h.a.Context.WriterOnline = false
	for _, p := range f.Feed.Profiles {
		h.a.Profiles[p.Scope.ProfileID] = p
	}
	for _, label := range []string{"A", "B"} {
		p := f.Feed.Profiles[label]
		key := delivery.RenderKey{Scope: p.Scope, ConfigRef: p.ConfigRef, PublicEntryRef: p.Path.PublicEntryRef,
			PublishedRevision: p.Path.PublishedRevision, ConfigFence: p.Fence}
		h.issued[p.ConfigRef] = delivery.ResolvedEntry{Key: key, ClientEntry: "synthetic-" + label}
	}
	h.key = delivery.ReadKey{AccountID: h.caller.AccountID, SubscriptionID: h.caller.SubscriptionID,
		BearerRevision: h.caller.BearerRevision, Representation: representation}
	h.config = delivery.Config{
		Query: feed.Query{Representation: representation, Protocols: f.Feed.Context.Protocols},
		Now:   func() time.Time { return h.now },
		Authenticator: authFunc(func(*http.Request) (feed.Caller, error) {
			h.calls = append(h.calls, "auth")
			return h.caller, nil
		}),
		Snapshot: snapshotFunc(func(_ context.Context, key delivery.ReadKey) (feed.Snapshot, error) {
			h.calls = append(h.calls, "snapshot")
			if key != h.key {
				t.Fatal("snapshot lookup was not scoped to the authorized representation and caller")
			}
			return h.s, nil
		}),
		Authority: authorityFunc(func(_ context.Context, key delivery.ReadKey) (feed.Authority, error) {
			h.calls = append(h.calls, "authority")
			if key != h.key {
				t.Fatal("authority lookup was not scoped to the authorized representation and caller")
			}
			return h.a, nil
		}),
		Resolver: resolveFunc(func(_ context.Context, key delivery.RenderKey) (delivery.ResolvedEntry, error) {
			got, ok := h.issued[key.ConfigRef]
			if !ok || key != got.Key {
				t.Fatal("resolver did not receive an exact, independently issued EDGE/config key")
			}
			h.calls = append(h.calls, got.ClientEntry)
			return got, nil
		}),
		Formatter: formatFunc(func(_ context.Context, header feed.Header, entries []string) (delivery.Formatted, error) {
			h.calls = append(h.calls, "format")
			if !reflect.DeepEqual(header, f.Feed.Owner.Header) {
				t.Fatal("formatter did not receive the one owner aggregate")
			}
			return delivery.Formatted{Body: strings.Join(entries, "\n"), SubscriptionUserinfo: userinfo,
				ContentType: "text/plain; charset=utf-8"}, nil
		}),
	}
	return h
}

type authFunc func(*http.Request) (feed.Caller, error)

func (f authFunc) Authenticate(r *http.Request) (feed.Caller, error) { return f(r) }

type snapshotFunc func(context.Context, delivery.ReadKey) (feed.Snapshot, error)

func (f snapshotFunc) Snapshot(ctx context.Context, key delivery.ReadKey) (feed.Snapshot, error) {
	return f(ctx, key)
}

type authorityFunc func(context.Context, delivery.ReadKey) (feed.Authority, error)

func (f authorityFunc) Authority(ctx context.Context, key delivery.ReadKey) (feed.Authority, error) {
	return f(ctx, key)
}

type resolveFunc func(context.Context, delivery.RenderKey) (delivery.ResolvedEntry, error)

func (f resolveFunc) Resolve(ctx context.Context, key delivery.RenderKey) (delivery.ResolvedEntry, error) {
	return f(ctx, key)
}

type formatFunc func(context.Context, feed.Header, []string) (delivery.Formatted, error)

func (f formatFunc) Format(ctx context.Context, header feed.Header, entries []string) (delivery.Formatted, error) {
	return f(ctx, header, entries)
}

func record(handler http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec
}

func assertSuccess(t *testing.T, rec *httptest.ResponseRecorder, body string) {
	t.Helper()
	res := rec.Result()
	if res.StatusCode != http.StatusOK || rec.Body.String() != body {
		t.Fatalf("want one successful response with %q; got status %d", body, res.StatusCode)
	}
	if !reflect.DeepEqual(res.Header.Values("Subscription-Userinfo"), []string{userinfo}) {
		t.Fatal("want one logical subscription header independent of entry count")
	}
	if res.Header.Get("Cache-Control") != "no-store, private" || res.Header.Get("Vary") != "User-Agent" {
		t.Fatal("response must not be stored and must preserve User-Agent variation")
	}
}

func TestDeliveryReturnsBothVerifiedEntriesWithOneOwnerHeader(t *testing.T) {
	h := setup(t)
	rec := record(delivery.New(h.config))
	assertSuccess(t, rec, "synthetic-A\nsynthetic-B")
	h.assertNoDisclosure(t, rec)
	if want := []string{"auth", "authority", "snapshot", "synthetic-A", "synthetic-B", "format", "auth"}; !reflect.DeepEqual(h.calls, want) {
		t.Fatalf("wanted one scoped read, both protected resolutions, one format call and commit authentication; got %v", h.calls)
	}
}
