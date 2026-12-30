package delivery_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

func TestDeliveryOnlyOmitsExplicitEmptyLocalMiss(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result func(delivery.ResolvedEntry) (delivery.ResolvedEntry, error)
		keep   bool
	}{
		{"exact_miss", func(delivery.ResolvedEntry) (delivery.ResolvedEntry, error) {
			return delivery.ResolvedEntry{}, delivery.ErrFragmentMissing
		}, true},
		{"bare_feed_unavailable", func(delivery.ResolvedEntry) (delivery.ResolvedEntry, error) {
			return delivery.ResolvedEntry{}, feed.ErrUnavailable
		}, false},
		{"wrapped_miss", func(delivery.ResolvedEntry) (delivery.ResolvedEntry, error) {
			return delivery.ResolvedEntry{}, fmt.Errorf("adapter failure: %w", delivery.ErrFragmentMissing)
		}, false},
		{"miss_with_key", func(e delivery.ResolvedEntry) (delivery.ResolvedEntry, error) {
			return delivery.ResolvedEntry{Key: e.Key}, delivery.ErrFragmentMissing
		}, false},
		{"miss_with_content", func(e delivery.ResolvedEntry) (delivery.ResolvedEntry, error) {
			return delivery.ResolvedEntry{ClientEntry: e.ClientEntry}, delivery.ErrFragmentMissing
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			original := h.config.Resolver
			h.config.Resolver = resolveFunc(func(ctx context.Context, key delivery.RenderKey) (delivery.ResolvedEntry, error) {
				entry, err := original.Resolve(ctx, key)
				if err != nil || entry.ClientEntry != "synthetic-B" {
					return entry, err
				}
				return tc.result(entry)
			})
			rec := record(delivery.New(h.config))
			if tc.keep {
				assertSuccess(t, rec, "synthetic-A")
				if !slices.Equal(h.calls, []string{"auth", "authority", "snapshot", "synthetic-A", "synthetic-B", "format", "auth"}) {
					t.Fatal("expected both scoped lookups, one render and commit reauthentication")
				}
			} else {
				h.assertFailure(t, rec, http.StatusServiceUnavailable, "UNAVAILABLE")
				if slices.Contains(h.calls, "format") {
					t.Fatal("a non-local failure allowed a partial result to reach formatting")
				}
			}
		})
	}
}

func TestDeliveryRechecksBearerAndFullProjectionAfterLocalMiss(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"bearer_revoked", http.StatusUnauthorized, "UNAUTHENTICATED"},
		{"omitted_probe_expires", http.StatusServiceUnavailable, "UNTRUSTED_SNAPSHOT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			deadline := h.now.Add(time.Second)
			missingA := h.s.Entries[0].Scope.ProfileID
			h.a.Profiles[missingA].Path.Probe.ValidUntil = deadline
			original := h.config.Resolver
			h.config.Resolver = resolveFunc(func(ctx context.Context, key delivery.RenderKey) (delivery.ResolvedEntry, error) {
				e, err := original.Resolve(ctx, key)
				if err == nil && key.Scope.ProfileID == missingA {
					return delivery.ResolvedEntry{}, delivery.ErrFragmentMissing
				}
				return e, err
			})
			formatter := h.config.Formatter
			h.config.Formatter = formatFunc(func(ctx context.Context, header feed.Header, entries []string) (delivery.Formatted, error) {
				if !slices.Equal(entries, []string{"synthetic-B"}) {
					t.Fatal("only independently resolved B should have reached formatting")
				}
				if tc.status == http.StatusUnauthorized {
					h.caller.CredentialCurrent = false // same clock
				} else {
					h.now = deadline // the omitted A expires, B is still fresh
				}
				return formatter.Format(ctx, header, entries)
			})
			h.assertFailure(t, record(delivery.New(h.config)), tc.status, tc.code)
			if !slices.Equal(h.calls, []string{"auth", "authority", "snapshot", "synthetic-A", "synthetic-B", "format", "auth"}) {
				t.Fatal("expected exactly one read, one pass over the fragments and a commit check")
			}
		})
	}
}
