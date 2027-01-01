//go:build fleet_descriptor_handoff && fleet_publication_pg

// newCatalogJourney: the canonical synthetic CF scenario and its publisher wire,
// re-issued for one independently minted catalog account and subscription.
// Only typed, exact replacements are applied to private copies of the inputs,
// before any issuance; stored goldens and issued evidence are never rewritten.
// Every value is synthetic. Failures print fixed step names only, never an
// identifier.
package descriptorhandoff_test

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
)

// The canonical values replaced for the selected subscription only. Anything
// else, including the foreign cf...02 subscription, is left exactly as stored.
const (
	catJourneyOldAccount      = "cf000000-0000-4000-8000-000000000001"
	catJourneyOldSubscription = "ce000000-0000-4000-8000-000000000002"
	catJourneyOldRevision     = "8"
	catJourneyOldEpoch        = "9"
	// The initial create-only catalog slice: subscription.Revision 1 is the
	// entitlement revision and the created ledger epoch is 1.
	catJourneyRevision = "1"
	catJourneyEpoch    = "1"
	// The initial bound bearer generation registered by CreateWithBearer.
	catJourneyOldBearer = "43"
	catJourneyBearer    = "1"
)

var catJourneyUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// catRemapper rewrites one decoded JSON tree. Replacements are keyed on exact
// field names and exact current values; anything unexpected fails the step.
type catRemapper struct {
	t                    *testing.T
	account, subscr      string // the minted replacements
	revisions, epochs    int
	accounts, subscripts int
	bearers              int
}

func (r *catRemapper) fail(step string) { r.t.Helper(); r.t.Fatal("catalog journey remap: " + step) }

// selected reports whether this object itself names the selected subscription,
// either directly (entitlement, snapshot) or through its own scope.
func catSelected(m map[string]any) bool {
	if s, ok := m["subscriptionId"].(string); ok && s == catJourneyOldSubscription {
		return true
	}
	if sc, ok := m["scope"].(map[string]any); ok {
		if s, ok := sc["subscriptionId"].(string); ok && s == catJourneyOldSubscription {
			return true
		}
	}
	return false
}

// exact replaces one decimal string that must currently be want.
func (r *catRemapper) exact(v any, want, to, step string) string {
	r.t.Helper()
	if s, ok := v.(string); !ok || s != want {
		r.fail(step)
	}
	return to
}

// walk returns a rewritten copy. fence is true for the value of a "fence" key of
// an object that names the selected subscription.
func (r *catRemapper) walk(node any, fence bool) any {
	switch v := node.(type) {
	case map[string]any:
		selected := catSelected(v)
		out := make(map[string]any, len(v))
		for k, child := range v {
			switch {
			case (selected || fence) && k == "entitlementRevision":
				out[k] = r.exact(child, catJourneyOldRevision, catJourneyRevision, "entitlement revision input")
				r.revisions++
			case selected && k == "bearerRevision":
				out[k] = r.exact(child, catJourneyOldBearer, catJourneyBearer, "bearer revision input")
				r.bearers++
			case selected && k == "quotaEpoch":
				out[k] = r.exact(child, catJourneyOldEpoch, catJourneyEpoch, "quota epoch input")
				r.epochs++
			case selected && k == "fence":
				out[k] = r.walk(child, true)
			default:
				out[k] = r.walk(child, false)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = r.walk(child, false)
		}
		return out
	case string:
		switch v {
		case catJourneyOldAccount:
			r.accounts++
			return r.account
		case catJourneyOldSubscription:
			r.subscripts++
			return r.subscr
		}
		return v
	default: // json.Number, bool, nil
		return v
	}
}

func catDecode(t *testing.T, b []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal("catalog journey remap: decode")
	}
	if _, err := dec.Token(); err != io.EOF {
		t.Fatal("catalog journey remap: trailing input")
	}
	return v
}

func catEncode(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal("catalog journey remap: encode")
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// catStrings collects every string value of a decoded tree.
func catStrings(node any, into map[string]bool) {
	switch v := node.(type) {
	case map[string]any:
		for _, c := range v {
			catStrings(c, into)
		}
	case []any:
		for _, c := range v {
			catStrings(c, into)
		}
	case string:
		into[v] = true
	}
}

// catRemap returns remapped copies of the scenario and the publisher wire. The
// inputs are never modified.
func catRemap(t *testing.T, rc catalog.Receipt, scenario, wire []byte) (newScenario, newWire []byte) {
	t.Helper()
	sc, wr := catDecode(t, scenario), catDecode(t, wire)

	// Independently minted identifiers: canonical, distinct from each other and
	// from every value of either canonical input.
	used := map[string]bool{}
	catStrings(sc, used)
	catStrings(wr, used)
	if !catJourneyUUID.MatchString(rc.AccountID) || !catJourneyUUID.MatchString(rc.SubscriptionID) ||
		rc.AccountID == rc.SubscriptionID || used[rc.AccountID] || used[rc.SubscriptionID] {
		t.Fatal("catalog journey: receipt identifiers are not independently minted")
	}

	r := &catRemapper{t: t, account: rc.AccountID, subscr: rc.SubscriptionID}
	newScenario = catEncode(t, r.walk(sc, false))
	// Scenario: the two fixed UUIDs and both numbers must all have been present.
	if r.accounts == 0 || r.subscripts == 0 || r.revisions == 0 || r.epochs == 0 || r.bearers != 2 {
		t.Fatal("catalog journey remap: expected scenario inputs were missing")
	}
	r.revisions, r.epochs, r.accounts, r.subscripts, r.bearers = 0, 0, 0, 0, 0
	newWire = catEncode(t, r.walk(wr, false))
	// The publisher wire carries the subscription but no revision or epoch.
	if r.subscripts == 0 || r.revisions != 0 || r.epochs != 0 || r.bearers != 0 {
		t.Fatal("catalog journey remap: unexpected publisher wire inputs")
	}
	return newScenario, newWire
}

// newCatalogJourney builds a managed journey whose account and subscription are
// the catalog receipt's, with entitlement revision 1, quota epoch 1 and an
// unlimited feed template (the PG test sets the finite quota independently).
// All of E05's issuance, ACK acceptance and descriptor checks run on the
// remapped inputs exactly as on the canonical ones.
func newCatalogJourney(t *testing.T, rc catalog.Receipt) *managedJourney {
	t.Helper()
	scenario := contract(t, "cf/scenarios.golden.json")
	wire := golden(t, "cf/wire.golden.json", "all-available")
	scenarioCopy, wireCopy := bytes.Clone(scenario), bytes.Clone(wire)

	newScenario, newWire := catRemap(t, rc, scenario, wire)
	j := newJointFrom(t, jointOptions{}, newScenario, newWire)
	x := newJointHTTPFor(t, j)

	// The stored canonical inputs are unchanged and still canonical.
	if !bytes.Equal(scenario, scenarioCopy) || !bytes.Equal(wire, wireCopy) ||
		!bytes.Equal(contract(t, "cf/scenarios.golden.json"), scenarioCopy) ||
		!bytes.Equal(golden(t, "cf/wire.golden.json", "all-available"), wireCopy) {
		t.Fatal("catalog journey: a canonical input changed")
	}

	// Independently verify the issued fixture state against the receipt.
	auth, ent := j.authority, j.authority.Entitlement
	owner := j.fixtures.Feed.Owner
	if auth.Receipt == nil || auth.Caller == nil ||
		auth.Receipt.AccountID != rc.AccountID || auth.Receipt.SubscriptionID != rc.SubscriptionID ||
		auth.Caller.AccountID != rc.AccountID || auth.Caller.SubscriptionID != rc.SubscriptionID ||
		j.snapshot.SubscriptionID != rc.SubscriptionID || ent.SubscriptionID != rc.SubscriptionID ||
		x.owner.scope.AccountID != rc.AccountID || x.owner.scope.SubscriptionID != rc.SubscriptionID {
		t.Fatal("catalog journey: identity not bound to the receipt")
	}
	var epoch string
	if raw, ok := object(t, owner.Entitlement)["quotaEpoch"]; !ok {
		t.Fatal("catalog journey: missing quota epoch")
	} else {
		decode(t, raw, &epoch)
	}
	if auth.Caller.BearerRevision != catJourneyBearer {
		t.Fatal("catalog journey: unexpected bearer revision")
	}
	if ent.EntitlementRevision != catJourneyRevision || epoch != catJourneyEpoch {
		t.Fatal("catalog journey: unexpected entitlement revision or quota epoch")
	}
	// Unlimited, unexpiring, enabled template at the canonical 0/17 usage.
	h := auth.Receipt.Header
	if ent.QuotaBytes != "" || ent.ExpiresAt != nil || !ent.Enabled || len(ent.DisableReasons) != 0 || ent.PendingDurationMs != "" ||
		h.QuotaBytes != "" || h.ExpiresAt != nil || h.PendingDurationMs != "" ||
		h.Usage.UpBytes != "0" || h.Usage.DownBytes != "17" || h.Usage.Reason != "" ||
		j.snapshot.Header.QuotaBytes != "" || j.snapshot.Header.Usage.UpBytes != "0" || j.snapshot.Header.Usage.DownBytes != "17" ||
		j.snapshot.Header.Usage.Reason != "" || !j.snapshot.Header.Usage.ObservedAt.Equal(h.Usage.ObservedAt) {
		t.Fatal("catalog journey: unexpected unlimited template")
	}
	// Both VLESS entries and every fence of the selected subscription carry the
	// new revision; the canonical foreign binding keeps its own.
	for _, label := range []string{"A", "B"} {
		p := j.fixtures.Feed.Profiles[label]
		if p.Scope.SubscriptionID != rc.SubscriptionID || p.Fence.EntitlementRevision != catJourneyRevision ||
			j.current(label).Fence.EntitlementRevision != catJourneyRevision ||
			j.fixtures.Bindings[p.ConfigRef].Fence.EntitlementRevision != catJourneyRevision ||
			j.fixtures.Bindings[p.ConfigRef].Scope.SubscriptionID != rc.SubscriptionID {
			t.Fatal("catalog journey: a profile or binding was not remapped")
		}
	}
	if len(j.agents) != 2 || len(x.fragments.records) != 2 || len(x.publications.records) != 1 {
		t.Fatal("catalog journey: expected exactly two independently issued entries")
	}
	return &managedJourney{x: x}
}
