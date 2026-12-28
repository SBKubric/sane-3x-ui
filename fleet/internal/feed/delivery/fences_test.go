package delivery_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

const (
	testBearer   = "synthetic-private-bearer"
	testInternal = "192.0.2.19:8443"
	testError    = "synthetic-private-adapter-failure"
	foreignID    = "cf000000-0000-4000-8000-000000000099"
)

func (h *harness) assertNoDisclosure(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	forbidden := []string{testBearer, testInternal, testError, foreignID, h.key.AccountID, h.key.SubscriptionID, h.s.Revision}
	for _, entry := range h.issued {
		k := entry.Key
		forbidden = append(forbidden, k.Scope.ProfileID, k.Scope.ChainID, k.ConfigRef, k.PublicEntryRef,
			k.ConfigFence.NodeID, k.ConfigFence.AssignmentID, k.ConfigFence.AgentIncarnation, k.ConfigFence.OperationID,
			h.a.Profiles[k.Scope.ProfileID].AcceptedAck.RuntimeDigest)
	}
	var headers strings.Builder
	if err := rec.Result().Header.Write(&headers); err != nil {
		t.Fatal(err)
	}
	for _, value := range forbidden {
		if value != "" && (strings.Contains(rec.Body.String(), value) || strings.Contains(headers.String(), value)) {
			t.Fatal("protected data reached HTTP")
		}
	}
}

func (h *harness) assertFailure(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	res := rec.Result()
	if res.StatusCode != status {
		t.Fatalf("want %d %s, got HTTP %d", status, code, res.StatusCode)
	}
	if res.Header.Get("Cache-Control") != "no-store, private" || len(res.Header.Values("Subscription-Userinfo")) != 0 ||
		res.Header.Get("Location") != "" || res.Header.Get("ETag") != "" || res.Header.Get("Content-Type") != "application/json" {
		t.Fatal("failure must carry only safe non-cacheable response metadata")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body) != 3 || body["code"] != code || body["retryable"] != (status == 503) || body["message"] == "" {
		t.Fatal("want the safe existing C0 error shape and decision")
	}
	h.assertNoDisclosure(t, rec)
}

func TestDeliveryRevokesOnlyAWithoutWaitingForLocalDeny(t *testing.T) {
	h := setup(t)
	handler := delivery.New(h.config)
	assertSuccess(t, record(handler), "synthetic-A\nsynthetic-B")
	old := h.s.Entries[0].Descriptor // unchanged snapshot and old accepted local ALLOW
	p := h.a.Profiles[old.Scope.ProfileID]
	p.Access = "DENY"
	p.Fence.RevocationRevision = "12"
	h.a.Profiles[old.Scope.ProfileID] = p
	h.calls = nil
	assertSuccess(t, record(handler), "synthetic-B")
	if slices.Contains(h.calls, "synthetic-A") {
		t.Fatal("revoked A reached the renderer")
	}
}

func TestDeliveryCannotRestoreAnExpiredOrRevokedBearer(t *testing.T) {
	h := setup(t)
	valid := h.caller
	h.a.Caller = &valid // owner/old data cannot stand in for live authentication
	deadline := h.now.Add(time.Second)
	revoked := false
	h.config.Authenticator = authFunc(func(r *http.Request) (feed.Caller, error) {
		h.calls = append(h.calls, "auth")
		if r.Header.Get("X-Test-Credential") != testBearer || !h.now.Before(deadline) {
			return feed.Caller{}, fmt.Errorf("%s %s: %w", testError, testBearer, feed.ErrUnauthenticated)
		}
		c := valid
		c.CredentialCurrent = !revoked
		return c, nil
	})
	handler := delivery.New(h.config)
	request := func(credential string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Test-Credential", credential)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}
	assertSuccess(t, request(testBearer), "synthetic-A\nsynthetic-B")
	var first *http.Response
	var firstBody string
	for _, tc := range []struct {
		name, credential string
		revoked          bool
		now              time.Time
	}{
		{"missing", "", false, h.now},
		{"invalid", "synthetic-invalid", false, h.now},
		{"revoked", testBearer, true, h.now},
		{"expired", testBearer, false, deadline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.now, revoked, h.calls = tc.now, tc.revoked, nil
			rec := request(tc.credential)
			h.assertFailure(t, rec, http.StatusUnauthorized, "UNAUTHENTICATED")
			if !reflect.DeepEqual(h.calls, []string{"auth"}) {
				t.Fatal("rejected bearer reached protected lookup or formatting")
			}
			if first == nil {
				first, firstBody = rec.Result(), rec.Body.String()
			} else if rec.Body.String() != firstBody || !reflect.DeepEqual(rec.Result().Header, first.Header) {
				t.Fatal("different credential failures disclose different information")
			}
		})
	}
}

func TestDeliveryReauthenticatesSameBearerAtCommit(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
		elapsed    time.Duration
		change     func(*feed.Caller) error
	}{
		{name: "unchanged clock", status: http.StatusOK},
		{name: "just before bearer expiry", status: http.StatusOK, elapsed: time.Second - time.Nanosecond},
		{name: "exact bearer expiry", code: "UNAUTHENTICATED", status: http.StatusUnauthorized, elapsed: time.Second},
		{name: "revocation with unchanged clock", code: "UNAUTHENTICATED", status: http.StatusUnauthorized, change: func(c *feed.Caller) error {
			c.CredentialCurrent = false
			return nil
		}},
		{name: "revision changed", code: "UNTRUSTED_SNAPSHOT", status: http.StatusServiceUnavailable, change: func(c *feed.Caller) error {
			c.BearerRevision = "987654321"
			return nil
		}},
		{name: "account changed", code: "SCOPE_DENIED", status: http.StatusForbidden, change: func(c *feed.Caller) error {
			c.AccountID = foreignID
			return nil
		}},
		{name: "subscription changed", code: "SCOPE_DENIED", status: http.StatusForbidden, change: func(c *feed.Caller) error {
			c.SubscriptionID = foreignID
			return nil
		}},
		{name: "role changed", code: "SCOPE_DENIED", status: http.StatusForbidden, change: func(c *feed.Caller) error {
			c.Kind = "CABINET_SUBSCRIBER"
			return nil
		}},
		{name: "unknown authority", code: "UNTRUSTED_SNAPSHOT", status: http.StatusServiceUnavailable, change: func(*feed.Caller) error {
			return errors.New(testError + " " + testInternal + " " + testBearer)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			start := h.now
			deadline := start.Add(time.Second)
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("X-Test-Credential", testBearer)
			attempts, formatted := 0, false
			h.config.Authenticator = authFunc(func(req *http.Request) (feed.Caller, error) {
				attempts++
				if req != r || req.Header.Get("X-Test-Credential") != testBearer {
					t.Fatal("reauthentication must use the same request credential")
				}
				c := h.caller
				if attempts == 1 {
					return c, nil
				}
				if !formatted {
					t.Fatal("commit authentication happened before formatting finished")
				}
				if !h.now.Before(deadline) {
					return c, fmt.Errorf("%s %s: %w", testError, testBearer, feed.ErrUnauthenticated)
				}
				if tc.change != nil {
					err := tc.change(&c)
					return c, err
				}
				return c, nil
			})
			original := h.config.Formatter
			h.config.Formatter = formatFunc(func(ctx context.Context, header feed.Header, entries []string) (delivery.Formatted, error) {
				result, err := original.Format(ctx, header, entries)
				h.now, formatted = start.Add(tc.elapsed), true
				return result, err
			})
			rec := httptest.NewRecorder()
			delivery.New(h.config).ServeHTTP(rec, r)
			if tc.status == http.StatusOK {
				assertSuccess(t, rec, "synthetic-A\nsynthetic-B")
			} else {
				h.assertFailure(t, rec, tc.status, tc.code)
				if strings.Contains(rec.Body.String(), "synthetic-A") || strings.Contains(rec.Body.String(), "synthetic-B") ||
					rec.Result().Header.Get("Vary") != "" {
					t.Fatal("commit rejection exposed prepared response material")
				}
			}
			if !formatted || attempts != 2 {
				t.Fatalf("expected one initial check and one post-format check, got %d checks (formatted=%t)", attempts, formatted)
			}
		})
	}
}

func TestDeliverySamplesSnapshotClockAfterBearerRecheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offset  time.Duration
		expires bool
	}{
		{"just before snapshot expiry", -time.Nanosecond, false},
		{"exact snapshot expiry", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			deadline := h.now.Add(time.Second)
			h.s.ValidUntil, h.a.Receipt.ValidUntil = deadline, deadline
			original := h.config.Authenticator
			attempts := 0
			h.config.Authenticator = authFunc(func(r *http.Request) (feed.Caller, error) {
				attempts++
				if attempts == 2 {
					h.now = deadline.Add(tc.offset)
				}
				return original.Authenticate(r)
			})
			rec := record(delivery.New(h.config))
			if tc.expires {
				h.assertFailure(t, rec, http.StatusServiceUnavailable, "UNTRUSTED_SNAPSHOT")
			} else {
				assertSuccess(t, rec, "synthetic-A\nsynthetic-B")
			}
			if attempts != 2 {
				t.Fatalf("expected two bearer checks, got %d", attempts)
			}
		})
	}
}

func TestDeliveryRejectsUnusableViewsWithoutFormatting(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
		change     func(*harness)
	}{
		{"exact snapshot expiry", "UNTRUSTED_SNAPSHOT", 503, func(h *harness) {
			h.s.ValidUntil = h.now
			h.a.Receipt.ValidUntil = h.now
		}},
		{"offline half-hour bound", "UNTRUSTED_SNAPSHOT", 503, func(h *harness) { h.now = h.s.AsOf.Add(30 * time.Minute) }},
		{"unproven time", "UNTRUSTED_SNAPSHOT", 503, func(h *harness) { h.now = time.Time{} }},
		{"unproven owner receipt", "UNTRUSTED_SNAPSHOT", 503, func(h *harness) { h.a.Receipt = nil }},
		{"unproven watermark", "UNTRUSTED_SNAPSHOT", 503, func(h *harness) { h.a.Context.CurrentAuthorityWatermark = "42" }},
		{"new bearer cannot reuse old publication", "UNTRUSTED_SNAPSHOT", 503, func(h *harness) {
			h.caller.BearerRevision, h.key.BearerRevision = "44", "44"
		}},
		{"equal revision foreign snapshot", "UNTRUSTED_SNAPSHOT", 503, func(h *harness) { h.s.SubscriptionID = foreignID }},
		{"foreign account receipt", "SCOPE_DENIED", 403, func(h *harness) { h.a.Receipt.AccountID = foreignID }},
		{"exact entitlement expiry", "SCOPE_DENIED", 403, func(h *harness) {
			h.s.Header.ExpiresAt, h.a.Receipt.Header.ExpiresAt, h.a.Entitlement.ExpiresAt = &h.now, &h.now, &h.now
		}},
		{"subscription revoked", "SCOPE_DENIED", 403, func(h *harness) { h.a.Entitlement.Enabled = false }},
		{"no eligible entries", "UNAVAILABLE", 503, func(h *harness) { h.s.Entries = nil }},
		{"no country fallback", "UNAVAILABLE", 503, func(h *harness) { h.config.Query.Country = "ZZ" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			tc.change(h)
			h.assertFailure(t, record(delivery.New(h.config)), tc.status, tc.code)
			if slices.Contains(h.calls, "synthetic-A") || slices.Contains(h.calls, "synthetic-B") || slices.Contains(h.calls, "format") {
				t.Fatal("unusable view reached resolver or formatter")
			}
		})
	}
}

func TestDeliveryOmitsForeignEntryButKeepsIndependentB(t *testing.T) {
	h := setup(t)
	a := &h.s.Entries[0]
	a.Scope.SubscriptionID, a.Descriptor.Scope.SubscriptionID = foreignID, foreignID
	rec := record(delivery.New(h.config))
	assertSuccess(t, rec, "synthetic-B")
	h.assertNoDisclosure(t, rec)
	if slices.Contains(h.calls, "synthetic-A") {
		t.Fatal("foreign A reached the renderer")
	}
}

func TestDeliveryDoesNotResolveWithIncompleteAuthentication(t *testing.T) {
	h := setup(t)
	h.caller.SubscriptionID = ""
	h.key.SubscriptionID = "" // permit the fake to report any accidental lookup
	h.assertFailure(t, record(delivery.New(h.config)), http.StatusServiceUnavailable, "UNTRUSTED_SNAPSHOT")
	if !reflect.DeepEqual(h.calls, []string{"auth"}) {
		t.Fatal("an incomplete caller must not trigger an unscoped lookup")
	}
}

func TestDeliveryDoesNotAggregateTunnelExports(t *testing.T) {
	h := setup(t)
	h.config.Query.Protocols = []string{"VLESS", "WG"}
	h.assertFailure(t, record(delivery.New(h.config)), http.StatusServiceUnavailable, "UNTRUSTED_SNAPSHOT")
	if !reflect.DeepEqual(h.calls, []string{"auth"}) {
		t.Fatal("mixed subscription/export policy must not reach protected adapters")
	}
}

func TestDeliveryDoesNotCommitWhenSnapshotOrOnlyOneProbeExpiresDuringFormatting(t *testing.T) {
	for _, name := range []string{"owner snapshot", "only A's EDGE probe"} {
		t.Run(name, func(t *testing.T) {
			h := setup(t)
			deadline := h.now.Add(time.Second)
			if name == "owner snapshot" {
				h.s.ValidUntil, h.a.Receipt.ValidUntil = deadline, deadline
			} else {
				p := h.a.Profiles[h.s.Entries[0].Scope.ProfileID]
				p.Path.Probe.ValidUntil = deadline
			}
			original := h.config.Formatter
			h.config.Formatter = formatFunc(func(ctx context.Context, header feed.Header, entries []string) (delivery.Formatted, error) {
				result, err := original.Format(ctx, header, entries)
				h.now = deadline // crossing the cutoff while assembling, at the exact boundary
				return result, err
			})
			h.assertFailure(t, record(delivery.New(h.config)), http.StatusServiceUnavailable, "UNTRUSTED_SNAPSHOT")
		})
	}
}

func TestDeliveryRendererRejectsWrongScopeOrVersionAndDoesNotCommitA(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*delivery.ResolvedEntry)
	}{
		{"foreign profile", func(e *delivery.ResolvedEntry) { e.Key.Scope.ProfileID = foreignID }},
		{"foreign edge", func(e *delivery.ResolvedEntry) { e.Key.PublicEntryRef = foreignID }},
		{"stale publication", func(e *delivery.ResolvedEntry) { e.Key.PublishedRevision = "1" }},
		{"wrong config", func(e *delivery.ResolvedEntry) { e.Key.ConfigRef = foreignID }},
		{"stale config", func(e *delivery.ResolvedEntry) { e.Key.ConfigFence.DocumentRevision = "17" }},
		{"empty render", func(e *delivery.ResolvedEntry) { e.ClientEntry = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			original := h.config.Resolver
			h.config.Resolver = resolveFunc(func(ctx context.Context, key delivery.RenderKey) (delivery.ResolvedEntry, error) {
				result, err := original.Resolve(ctx, key)
				if result.ClientEntry == "synthetic-B" {
					tc.edit(&result)
				}
				return result, err
			})
			h.assertFailure(t, record(delivery.New(h.config)), http.StatusServiceUnavailable, "UNAVAILABLE")
			if !slices.Contains(h.calls, "synthetic-A") || !slices.Contains(h.calls, "synthetic-B") || slices.Contains(h.calls, "format") {
				t.Fatal("failure on B must discard already resolved A before formatting")
			}
		})
	}
}

func TestDeliveryDoesNotDiscloseAdapterErrorsOrPartialOutput(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"authentication", "UNTRUSTED_SNAPSHOT"},
		{"snapshot", "UNTRUSTED_SNAPSHOT"},
		{"authority", "UNTRUSTED_SNAPSHOT"},
		{"resolver", "UNAVAILABLE"},
		{"formatter", "UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			err := errors.New(testError + " " + testInternal + " " + testBearer + " " + h.s.Entries[0].Descriptor.ConfigRef)
			switch tc.name {
			case "authentication":
				h.config.Authenticator = authFunc(func(*http.Request) (feed.Caller, error) { return h.caller, err })
			case "snapshot":
				h.config.Snapshot = snapshotFunc(func(context.Context, delivery.ReadKey) (feed.Snapshot, error) { return h.s, err })
			case "authority":
				h.config.Authority = authorityFunc(func(context.Context, delivery.ReadKey) (feed.Authority, error) { return h.a, err })
			case "resolver":
				original := h.config.Resolver
				h.config.Resolver = resolveFunc(func(ctx context.Context, key delivery.RenderKey) (delivery.ResolvedEntry, error) {
					entry, originalErr := original.Resolve(ctx, key)
					if entry.ClientEntry == "synthetic-B" {
						return entry, err
					}
					return entry, originalErr
				})
			case "formatter":
				h.config.Formatter = formatFunc(func(context.Context, feed.Header, []string) (delivery.Formatted, error) {
					return delivery.Formatted{Body: testInternal, SubscriptionUserinfo: testBearer, ContentType: "text/plain"}, err
				})
			}
			rec := httptest.NewRecorder()
			rec.Header().Set("Subscription-Userinfo", "old uncommitted header")
			delivery.New(h.config).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			h.assertFailure(t, rec, http.StatusServiceUnavailable, tc.code)
			if strings.Contains(rec.Body.String(), "synthetic-A") || strings.Contains(rec.Body.String(), "synthetic-B") {
				t.Fatal("failure included partial client content")
			}
		})
	}
}

func TestDeliveryDoesNotCommitMalformedFormatterOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*delivery.Formatted)
	}{
		{"empty response", func(r *delivery.Formatted) { r.Body = "" }},
		{"empty header", func(r *delivery.Formatted) { r.SubscriptionUserinfo = "" }},
		{"header injection", func(r *delivery.Formatted) { r.SubscriptionUserinfo += "\r\nX-Leak: " + testBearer }},
		{"invalid content type", func(r *delivery.Formatted) { r.ContentType = "not a media type" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			original := h.config.Formatter
			h.config.Formatter = formatFunc(func(ctx context.Context, header feed.Header, entries []string) (delivery.Formatted, error) {
				result, err := original.Format(ctx, header, entries)
				tc.edit(&result)
				return result, err
			})
			h.assertFailure(t, record(delivery.New(h.config)), http.StatusServiceUnavailable, "UNAVAILABLE")
		})
	}
}
