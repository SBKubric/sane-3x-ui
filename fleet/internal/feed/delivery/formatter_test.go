package delivery_test

import (
	"encoding/base64"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery/vlesslist"
)

const (
	linkA = "vless://11111111-1111-4111-8111-111111111111@edge-a.example:443?security=tls&sni=edge-a.example&type=tcp#Default"
	linkB = "vless://22222222-2222-4222-8222-222222222222@edge-b.example:8443?extra=%7B%22xPaddingBytes%22%3A%22100-500%22%7D&host=edge-b.example&mode=auto&path=%2Fshare&security=tls&type=xhttp#DE%20%2F%20Route%20B"
)

func useClientFragments(h *harness, a, b string) {
	for i, uri := range []string{a, b} {
		ref := h.s.Entries[i].Descriptor.ConfigRef
		resolved := h.issued[ref]
		resolved.ClientEntry = uri
		h.issued[ref] = resolved
	}
}

func TestLegacyVLESSDeliveryWritesBothProfiles(t *testing.T) {
	h := setup(t)
	useClientFragments(h, linkA, linkB)
	rec := record(vlesslist.New(h.config, false))
	// The legacy raw-list serializer adds LF after each fragment, including the last.
	assertSuccess(t, rec, linkA+"\n"+linkB+"\n")
	if rec.Result().Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatal("unexpected media type for the legacy list")
	}
	h.assertNoDisclosure(t, rec)
}

func TestLegacyVLESSDeliveryMatchesLegacyOracle(t *testing.T) {
	raw, err := os.ReadFile("testdata/legacy-list.txt")
	if err != nil {
		t.Fatal(err)
	}
	// Legacy SUBController verifies this same fixture with the real URI
	// serializer, including both externalProxy lines in B's fragment.
	a, rest, ok := strings.Cut(string(raw), "\n")
	b, terminated := strings.CutSuffix(rest, "\n")
	if !ok || !terminated || strings.Count(b, "\n") != 1 {
		t.Fatal("want one line in A and two in B, all LF-terminated in the oracle")
	}
	for _, tc := range []struct {
		name   string
		base64 bool
	}{
		{"raw", false}, {"base64", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			useClientFragments(h, a, b)
			handler := vlesslist.New(h.config, tc.base64)
			check := func(want string) {
				t.Helper()
				if tc.base64 {
					want = base64.StdEncoding.EncodeToString([]byte(want))
				}
				rec := record(handler)
				assertSuccess(t, rec, want)
				if rec.Result().Header.Get("Content-Type") != "text/plain; charset=utf-8" {
					t.Fatal("unexpected legacy text media type")
				}
				h.assertNoDisclosure(t, rec)
			}
			check(string(raw))
			h.s.Entries[0], h.s.Entries[1] = h.s.Entries[1], h.s.Entries[0]
			check(b + "\n" + a + "\n")
			h.s.Entries = h.s.Entries[:1] // base64 for just B requires padding
			check(b + "\n")
		})
	}
}

func TestLegacyVLESSDeliveryRetainsBWithoutRenderableA(t *testing.T) {
	for _, state := range []string{"down", "unknown", "absent"} {
		t.Run(state, func(t *testing.T) {
			h := setup(t)
			useClientFragments(h, linkA, linkB)
			handler := vlesslist.New(h.config, false)
			assertSuccess(t, record(handler), linkA+"\n"+linkB+"\n")
			switch state {
			case "down":
				h.s, _ = readFixture(t, "one-entry-down")
				// Independently acknowledged revision from the CF down scenario.
				h.a.Receipt.Revision = "9007199254740994"
			case "unknown":
				h.s.Entries[0] = feed.Candidate{Scope: h.s.Entries[0].Scope, Availability: "UNKNOWN"}
			case "absent":
				h.s.Entries = h.s.Entries[1:]
			}
			h.calls = nil
			rec := record(handler)
			assertSuccess(t, rec, linkB+"\n")
			if !slices.Equal(h.calls, []string{"auth", "authority", "snapshot", linkB, "auth"}) {
				t.Fatal("only B should be resolved, with the original subscription checked at commit")
			}
			h.assertNoDisclosure(t, rec)
		})
	}
}

func TestLegacyVLESSDeliveryUsesOneExactFiniteOwnerHeader(t *testing.T) {
	h := setup(t)
	useClientFragments(h, linkA, linkB)
	expiry := time.Unix(1798156800, 987654321).UTC()
	header := h.s.Header
	header.QuotaBytes, header.ExpiresAt = "9007199254741001", &expiry
	header.Usage.UpBytes, header.Usage.DownBytes = "9007199254740995", "6"
	h.s.Header, h.a.Receipt.Header = header, header
	h.a.Entitlement.QuotaBytes, h.a.Entitlement.ExpiresAt = header.QuotaBytes, &expiry

	rec := record(vlesslist.New(h.config, false))
	want := []string{"upload=9007199254740995; download=6; total=9007199254741001; expire=1798156800"}
	res := rec.Result()
	if res.StatusCode != http.StatusOK || !slices.Equal(res.Header.Values("Subscription-Userinfo"), want) ||
		rec.Body.String() != linkA+"\n"+linkB+"\n" {
		t.Fatal("expected the two profiles and one lossless owner header in legacy units")
	}
	h.assertNoDisclosure(t, rec)
}

func TestLegacyVLESSDeliveryDoesNotInventValuesForUnrepresentableHeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*feed.Header)
	}{
		{"unknown-usage", func(h *feed.Header) { h.Usage = feed.Usage{Reason: "NOT_OBSERVED"} }},
		{"stale-usage", func(h *feed.Header) { h.Usage = feed.Usage{Reason: "STALE", ObservedAt: h.Usage.ObservedAt} }},
		{"deferred-expiry", func(h *feed.Header) { h.PendingDurationMs = "3600000" }},
		{"counter-overflow", func(h *feed.Header) { h.Usage.UpBytes = "9223372036854775808" }},
		{"quota-overflow", func(h *feed.Header) { h.QuotaBytes = "9223372036854775808" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			h.a.Context.WriterOnline = true
			useClientFragments(h, linkA, linkB)
			tc.change(&h.s.Header)
			h.a.Receipt.Header = h.s.Header
			h.a.Entitlement.PendingDurationMs, h.a.Entitlement.QuotaBytes = h.s.Header.PendingDurationMs, h.s.Header.QuotaBytes

			rec := record(vlesslist.New(h.config, false))
			h.assertFailure(t, rec, http.StatusServiceUnavailable, "UNAVAILABLE")
			if !slices.Equal(h.calls, []string{"auth", "authority", "snapshot", linkA, linkB}) {
				t.Fatal("expected a renderer rejection after both eligible entries were selected")
			}
		})
	}
}

func TestLegacyVLESSDeliveryNeverCommitsAnEmptyOrMalformedList(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*harness)
	}{
		{"no-entries", func(h *harness) { h.s.Entries = nil }},
		{"non-vless-line", func(h *harness) { useClientFragments(h, linkA, linkB+"\n"+testInternal) }},
		{"carriage-return", func(h *harness) { useClientFragments(h, linkA, linkB+"\r") }},
		{"blank-line", func(h *harness) { useClientFragments(h, linkA, linkB+"\n\n"+linkB) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setup(t)
			useClientFragments(h, linkA, linkB)
			tc.change(h)
			rec := record(vlesslist.New(h.config, true))
			h.assertFailure(t, rec, http.StatusServiceUnavailable, "UNAVAILABLE")
			if rec.Body.String() != `{"code":"UNAVAILABLE","message":"Subscription unavailable","retryable":true}` {
				t.Fatal("expected the fixed error without any partial result")
			}
		})
	}
}
