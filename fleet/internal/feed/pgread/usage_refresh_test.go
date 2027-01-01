package pgread

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// Internal unit tests for refreshRows over independent synthetic fixtures. No
// database, driver, network or runtime is involved.

const (
	urfSub   = "123e4567-e89b-12d3-a456-426614174000"
	urfChain = "223e4567-e89b-12d3-a456-426614174001"
	urfInc   = "323e4567-e89b-12d3-a456-426614174002"
	urfNode  = "423e4567-e89b-12d3-a456-426614174003"
	urfAsg   = "523e4567-e89b-12d3-a456-426614174004"
	urfAcct  = "623e4567-e89b-12d3-a456-426614174006"
	urfChnB  = "223e4567-e89b-12d3-a456-426614174011"
	urfIncB  = "323e4567-e89b-12d3-a456-426614174012"
	urfProf  = "823e4567-e89b-12d3-a456-426614174010"
	urfOp    = "923e4567-e89b-12d3-a456-426614174011"
	urfOther = "723e4567-e89b-12d3-a456-426614174099"
)

var urfT0 = time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)

type urfCase struct {
	before, after UsageGeneration
	expected      int64
	now           time.Time
}

func (c *urfCase) views() []*handoff.OwnerView {
	return []*handoff.OwnerView{&c.before.List, &c.before.Config, &c.after.List, &c.after.Config}
}

func (c *urfCase) each(f func(*handoff.OwnerView)) {
	for _, v := range c.views() {
		f(v)
	}
}

func urfScope() feed.Scope {
	return feed.Scope{SubscriptionID: urfSub, ProfileID: urfProf, ChainID: urfChain, Protocol: "VLESS", Role: "DEFAULT"}
}

func urfFence() feed.Fence {
	return feed.Fence{NodeID: urfNode, AssignmentID: urfAsg, AssignmentGeneration: "1", AgentIncarnation: urfInc,
		OperationID: urfOp, DesiredRevision: "1", DocumentRevision: "1", TopologyRevision: "1",
		ProfileGeneration: "1", EntitlementRevision: "7", RevocationRevision: "1"}
}

func urfView(rep, id, rev string, asOf time.Time, up, down string, obs time.Time) handoff.OwnerView {
	exp := urfT0.Add(48 * time.Hour)
	hexp := exp
	rc := feed.Receipt{AccountID: urfAcct, SubscriptionID: urfSub, Revision: rev, Representation: rep,
		AuthorityWatermark: "5", BearerRevision: "3", AsOf: asOf, ValidUntil: urfT0.Add(10 * time.Minute),
		Header: feed.Header{QuotaBytes: "1000", ExpiresAt: &hexp,
			Usage: feed.Usage{UpBytes: up, DownBytes: down, ObservedAt: obs}}}
	return handoff.OwnerView{ObjectID: id, Authority: feed.Authority{
		Caller:  &feed.Caller{Kind: "FEED_BEARER", AccountID: urfAcct, SubscriptionID: urfSub, BearerRevision: "3", CredentialCurrent: true},
		Receipt: &rc,
		Entitlement: feed.Entitlement{SubscriptionID: urfSub, EntitlementRevision: "7", QuotaBytes: "1000",
			Enabled: true, ExpiresAt: &exp},
		Context:  feed.ReadContext{CurrentAuthorityWatermark: "5", WriterOnline: true},
		Profiles: map[string]feed.Profile{urfProf: {Scope: urfScope(), Fence: urfFence(), ConfigRef: "cfg-1", Kind: "PROFILE", Access: "ALLOW", Availability: "AVAILABLE"}},
		Bindings: map[string]feed.Binding{"cfg-1": {Scope: urfScope(), Fence: urfFence()}},
	}}
}

func urfCov(ack uint64) pgusage.Coverage {
	return pgusage.Coverage{Subscription: urfSub, Epoch: 11, VerifiedAt: urfT0.Add(-time.Minute), ValidUntil: urfT0.Add(10 * time.Minute),
		Reporters: []pgusage.Reporter{
			{Chain: urfChain, Incarnation: urfInc, Node: urfNode, Assignment: urfAsg, Generation: 3, MinAck: ack},
			{Chain: urfChnB, Incarnation: urfIncB, Node: urfNode, Assignment: urfAsg, Generation: 4, MinAck: 6},
		}}
}

func urfFixture() urfCase {
	bo, ao := urfT0.Add(-time.Minute), urfT0.Add(-30*time.Second)
	bt, at := urfT0, urfT0.Add(30*time.Second)
	return urfCase{
		before: UsageGeneration{
			List:     urfView("plain", "obj-b-list", "9", bt, "10", "7", bo),
			Config:   urfView(handoff.JSONRepresentation, "obj-b-cfg", "9", bt, "10", "7", bo),
			Coverage: urfCov(5)},
		after: UsageGeneration{
			List:     urfView("plain", "obj-a-list", "10", at, "10", "19", ao),
			Config:   urfView(handoff.JSONRepresentation, "obj-a-cfg", "10", at, "10", "19", ao),
			Coverage: urfCov(6)},
		expected: 1,
		now:      urfT0.Add(time.Minute),
	}
}

func urfRun(c urfCase) (UsageRefresh, error) {
	return refreshRows(c.before, c.after, c.expected, c.now)
}

func urfDenied(t *testing.T, name string, c urfCase) {
	t.Helper()
	tok, err := urfRun(c)
	if err != feed.ErrUntrustedSnapshot {
		t.Errorf("%s: err %v, want exactly ErrUntrustedSnapshot", name, err)
	}
	if !reflect.DeepEqual(tok, UsageRefresh{}) {
		t.Errorf("%s: non-zero token on failure", name)
	}
}

func urfEncode(t *testing.T, v handoff.OwnerView, cov pgusage.Coverage, seq int64) []byte {
	t.Helper()
	raw, err := EncodeCheckpoint(v, cov, seq)
	if err != nil || len(raw) == 0 {
		t.Fatalf("fixture encode: %v", err)
	}
	return raw
}

func TestUsageRefreshRowsPositive(t *testing.T) {
	c := urfFixture()
	tok, err := urfRun(c)
	if err != nil {
		t.Fatalf("err %v", err)
	}
	if tok.ready {
		t.Error("refreshRows must never mark the token ready")
	}
	if tok.expected != 1 || !tok.validFrom.Equal(c.now) || !tok.validUntil.Equal(urfT0.Add(10*time.Minute)) {
		t.Errorf("token window/expected wrong: %d %v %v", tok.expected, tok.validFrom, tok.validUntil)
	}
	gens := [2]UsageGeneration{c.before, c.after}
	views := [2][2]handoff.OwnerView{{gens[0].List, gens[0].Config}, {gens[1].List, gens[1].Config}}
	for i := 0; i < 2; i++ {
		v := views[0][i]
		w := views[1][i]
		r := tok.rows[i]
		wantKey := delivery.ReadKey{AccountID: urfAcct, SubscriptionID: urfSub, BearerRevision: "3", Representation: v.Authority.Receipt.Representation}
		if r.key != wantKey {
			t.Errorf("row %d key %+v", i, r.key)
		}
		if string(r.before) != string(urfEncode(t, v, gens[0].Coverage, 1)) {
			t.Errorf("row %d before bytes differ from EncodeCheckpoint at expected", i)
		}
		if string(r.after) != string(urfEncode(t, w, gens[1].Coverage, 2)) {
			t.Errorf("row %d after bytes differ from EncodeCheckpoint at expected+1", i)
		}
	}
	if tok.rows[0].key == tok.rows[1].key {
		t.Error("list and config rows share a key")
	}
}

func TestUsageRefreshRowsIgnoresTransientAndAliases(t *testing.T) {
	c := urfFixture()
	c.each(func(v *handoff.OwnerView) { v.Authority.Context.Now = urfT0.Add(99 * time.Hour) })
	// Aliased (shared) profile and binding maps between generations are equal, not a change.
	c.after.List.Authority.Profiles = c.before.List.Authority.Profiles
	c.after.List.Authority.Bindings = c.before.List.Authority.Bindings
	c.after.Config.Authority.Profiles = c.before.Config.Authority.Profiles
	snapshot := urfFixture()
	snapshot.each(func(v *handoff.OwnerView) { v.Authority.Context.Now = urfT0.Add(99 * time.Hour) })
	snapshot.after.List.Authority.Profiles = snapshot.before.List.Authority.Profiles
	snapshot.after.List.Authority.Bindings = snapshot.before.List.Authority.Bindings
	snapshot.after.Config.Authority.Profiles = snapshot.before.Config.Authority.Profiles
	if _, err := urfRun(c); err != nil {
		t.Fatalf("transient Now or shared maps refused: %v", err)
	}
	// Inputs are never mutated: compare against a twin built the same way.
	if !reflect.DeepEqual(c, snapshot) {
		t.Error("refreshRows mutated its inputs")
	}
	// Exact same Reporters backing array in both generations cannot increase a floor.
	a := urfFixture()
	a.after.Coverage.Reporters = a.before.Coverage.Reporters
	urfDenied(t, "aliased reporters", a)
}

func TestUsageRefreshRowsExpiryEarliest(t *testing.T) {
	c := urfFixture()
	e := urfT0.Add(5 * time.Minute)
	c.each(func(v *handoff.OwnerView) {
		x, y := e, e
		v.Authority.Entitlement.ExpiresAt = &x
		v.Authority.Receipt.Header.ExpiresAt = &y
	})
	tok, err := urfRun(c)
	if err != nil {
		t.Fatalf("err %v", err)
	}
	if !tok.validUntil.Equal(e) {
		t.Errorf("validUntil %v, want earliest expiry %v", tok.validUntil, e)
	}
	// Now at or after any bound is refused.
	x := urfFixture()
	x.now = urfT0.Add(10 * time.Minute)
	urfDenied(t, "now at receipt expiry", x)
	y := urfFixture()
	y.each(func(v *handoff.OwnerView) { p := y.now; v.Authority.Entitlement.ExpiresAt = &p })
	urfDenied(t, "now at entitlement expiry", y)
	z := urfFixture()
	z.each(func(v *handoff.OwnerView) { p := z.now.Add(-time.Second); v.Authority.Receipt.Header.ExpiresAt = &p })
	urfDenied(t, "header expired", z)
}

func TestUsageRefreshRowsUnlimitedQuota(t *testing.T) {
	c := urfFixture()
	c.each(func(v *handoff.OwnerView) {
		v.Authority.Entitlement.QuotaBytes = ""
		v.Authority.Receipt.Header.QuotaBytes = ""
	})
	if _, err := urfRun(c); err != nil {
		t.Fatalf("empty quota (unlimited) refused: %v", err)
	}
	// Summed totals must not overflow even when unlimited.
	o := urfFixture()
	o.each(func(v *handoff.OwnerView) {
		v.Authority.Entitlement.QuotaBytes = ""
		v.Authority.Receipt.Header.QuotaBytes = ""
	})
	max := fmt.Sprint(int64(math.MaxInt64))
	for _, v := range []*handoff.OwnerView{&o.before.List, &o.before.Config} {
		v.Authority.Receipt.Header.Usage.UpBytes, v.Authority.Receipt.Header.Usage.DownBytes = max, "0"
	}
	for _, v := range []*handoff.OwnerView{&o.after.List, &o.after.Config} {
		v.Authority.Receipt.Header.Usage.UpBytes, v.Authority.Receipt.Header.Usage.DownBytes = max, "1"
	}
	urfDenied(t, "sum overflow", o)
}

func TestUsageRefreshRowsExhaustion(t *testing.T) {
	quota := func(q string) urfCase {
		c := urfFixture()
		c.each(func(v *handoff.OwnerView) {
			v.Authority.Entitlement.QuotaBytes = q
			v.Authority.Receipt.Header.QuotaBytes = q
		})
		return c
	}
	if _, err := urfRun(quota("30")); err != nil {
		t.Errorf("total 29 of 30 refused: %v", err)
	}
	urfDenied(t, "total equals quota", quota("29"))
	urfDenied(t, "total over quota", quota("20"))
}

func TestUsageRefreshRowsRefused(t *testing.T) {
	gens := func(c *urfCase, f func(*UsageGeneration)) { f(&c.before); f(&c.after) }
	setUsage := func(v *handoff.OwnerView, up, down string) {
		v.Authority.Receipt.Header.Usage.UpBytes, v.Authority.Receipt.Header.Usage.DownBytes = up, down
	}
	afterBoth := func(c *urfCase, f func(*handoff.OwnerView)) { f(&c.after.List); f(&c.after.Config) }
	cases := []struct {
		name string
		mut  func(c *urfCase)
	}{
		{"expected zero", func(c *urfCase) { c.expected = 0 }},
		{"expected negative", func(c *urfCase) { c.expected = -1 }},
		{"expected max", func(c *urfCase) { c.expected = math.MaxInt64 }},
		{"now zero", func(c *urfCase) { c.now = time.Time{} }},
		{"now before after asof", func(c *urfCase) { c.now = c.after.List.Authority.Receipt.AsOf.Add(-time.Second) }},
		{"now after coverage", func(c *urfCase) {
			gens(c, func(g *UsageGeneration) { g.Coverage.ValidUntil = c.now })
		}},
		{"zero generations", func(c *urfCase) { c.before, c.after = UsageGeneration{}, UsageGeneration{} }},
		{"nil receipt before list", func(c *urfCase) { c.before.List.Authority.Receipt = nil }},
		{"nil receipt after config", func(c *urfCase) { c.after.Config.Authority.Receipt = nil }},
		{"nil caller before config", func(c *urfCase) { c.before.Config.Authority.Caller = nil }},
		{"nil caller after list", func(c *urfCase) { c.after.List.Authority.Caller = nil }},
		{"nil profiles", func(c *urfCase) { c.each(func(v *handoff.OwnerView) { v.Authority.Profiles = nil }) }},
		{"list is json", func(c *urfCase) { c.after.List.Authority.Receipt.Representation = handoff.JSONRepresentation }},
		{"list blank representation", func(c *urfCase) { c.before.List.Authority.Receipt.Representation = "" }},
		{"config not json", func(c *urfCase) { c.after.Config.Authority.Receipt.Representation = "plain" }},
		{"representation changes", func(c *urfCase) { c.after.List.Authority.Receipt.Representation = "other" }},
		{"list object blank", func(c *urfCase) { c.before.List.ObjectID = "" }},
		{"config object blank", func(c *urfCase) { c.after.Config.ObjectID = "" }},
		{"before pair same object", func(c *urfCase) { c.before.Config.ObjectID = c.before.List.ObjectID }},
		{"after pair same object", func(c *urfCase) { c.after.Config.ObjectID = c.after.List.ObjectID }},
		{"list object reused", func(c *urfCase) { c.after.List.ObjectID = c.before.List.ObjectID }},
		{"config object reused", func(c *urfCase) { c.after.Config.ObjectID = c.before.Config.ObjectID }},
		{"cross object reused", func(c *urfCase) { c.after.List.ObjectID = c.before.Config.ObjectID }},
		{"cross object reused 2", func(c *urfCase) { c.after.Config.ObjectID = c.before.List.ObjectID }},
		{"caller not current", func(c *urfCase) { c.after.List.Authority.Caller.CredentialCurrent = false }},
		{"caller kind", func(c *urfCase) { c.before.Config.Authority.Caller.Kind = "OTHER" }},
		{"caller foreign account", func(c *urfCase) { c.after.Config.Authority.Caller.AccountID = urfOther }},
		{"caller bearer", func(c *urfCase) { c.before.List.Authority.Caller.BearerRevision = "4" }},
		{"writer offline", func(c *urfCase) { c.after.List.Authority.Context.WriterOnline = false }},
		{"offline confirmed", func(c *urfCase) { c.before.Config.Authority.Context.OfflineEntitlementConfirmed = true }},
		{"entitlement disabled", func(c *urfCase) { c.after.Config.Authority.Entitlement.Enabled = false }},
		{"disable reason", func(c *urfCase) { c.before.List.Authority.Entitlement.DisableReasons = []string{"X"} }},
		{"list vs config watermark", func(c *urfCase) { c.after.Config.Authority.Context.CurrentAuthorityWatermark = "6" }},
		{"list vs config entitlement", func(c *urfCase) { c.before.Config.Authority.Entitlement.EntitlementRevision = "8" }},
		{"list vs config profile", func(c *urfCase) {
			p := c.after.Config.Authority.Profiles[urfProf]
			p.ConfigRef = "cfg-2"
			c.after.Config.Authority.Profiles[urfProf] = p
		}},
		{"list vs config revision", func(c *urfCase) { c.after.Config.Authority.Receipt.Revision = "11" }},
		{"list vs config asof", func(c *urfCase) { c.after.Config.Authority.Receipt.AsOf = c.now }},
		{"list vs config usage", func(c *urfCase) { setUsage(&c.after.Config, "10", "20") }},
		{"availability changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) {
				p := v.Authority.Profiles[urfProf]
				p.Availability = "UNAVAILABLE"
				v.Authority.Profiles[urfProf] = p
			})
		}},
		{"entitlement revision changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Entitlement.EntitlementRevision = "8" })
		}},
		{"watermark changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) {
				v.Authority.Context.CurrentAuthorityWatermark = "6"
				v.Authority.Receipt.AuthorityWatermark = "6"
			})
		}},
		{"binding changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) {
				b := v.Authority.Bindings["cfg-1"]
				b.Fence.DesiredRevision = "2"
				v.Authority.Bindings["cfg-1"] = b
			})
		}},
		{"bearer revision changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) {
				v.Authority.Receipt.BearerRevision = "4"
				v.Authority.Caller.BearerRevision = "4"
			})
		}},
		{"revision equal", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "9" }) }},
		{"revision lower", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "8" }) }},
		{"revision negative", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "-10" }) }},
		{"revision padded", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = " 10" }) }},
		{"revision leading zero", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "010" }) }},
		{"revision blank", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "" }) }},
		{"asof equal", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.AsOf = c.before.List.Authority.Receipt.AsOf })
		}},
		{"asof lower", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) {
				v.Authority.Receipt.AsOf = c.before.List.Authority.Receipt.AsOf.Add(-time.Second)
			})
		}},
		{"asof in future", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.AsOf = c.now.Add(time.Second) })
		}},
		{"usage unchanged", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { setUsage(v, "10", "7") }) }},
		{"up decreases", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { setUsage(v, "9", "19") }) }},
		{"down decreases", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { setUsage(v, "11", "6") }) }},
		{"usage not numeric", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { setUsage(v, "10", "x") }) }},
		{"usage signed", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { setUsage(v, "10", "+19") }) }},
		{"usage blank", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { setUsage(v, "", "19") }) }},
		{"observed decreases", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) {
				v.Authority.Receipt.Header.Usage.ObservedAt = c.before.List.Authority.Receipt.Header.Usage.ObservedAt.Add(-time.Second)
			})
		}},
		{"observed after asof", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) {
				v.Authority.Receipt.Header.Usage.ObservedAt = v.Authority.Receipt.AsOf.Add(time.Second)
			})
		}},
		{"observed in future", func(c *urfCase) {
			c.each(func(v *handoff.OwnerView) { v.Authority.Receipt.Header.Usage.ObservedAt = c.now.Add(time.Hour) })
		}},
		{"valid until extended", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.ValidUntil = urfT0.Add(11 * time.Minute) })
			gens(c, func(g *UsageGeneration) { g.Coverage.ValidUntil = urfT0.Add(11 * time.Minute) })
		}},
		{"valid until shortened", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.ValidUntil = urfT0.Add(9 * time.Minute) })
		}},
		{"header quota changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Receipt.Header.QuotaBytes = "2000" })
		}},
		{"entitlement quota changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Entitlement.QuotaBytes = "2000" })
		}},
		{"header expiry changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { e := urfT0.Add(49 * time.Hour); v.Authority.Receipt.Header.ExpiresAt = &e })
		}},
		{"entitlement expiry changed", func(c *urfCase) {
			afterBoth(c, func(v *handoff.OwnerView) { e := urfT0.Add(49 * time.Hour); v.Authority.Entitlement.ExpiresAt = &e })
		}},
		{"expiry removed", func(c *urfCase) { afterBoth(c, func(v *handoff.OwnerView) { v.Authority.Entitlement.ExpiresAt = nil }) }},
		{"coverage subscription", func(c *urfCase) { c.after.Coverage.Subscription = urfOther }},
		{"coverage epoch", func(c *urfCase) { c.after.Coverage.Epoch = 12 }},
		{"coverage verified", func(c *urfCase) { c.after.Coverage.VerifiedAt = c.before.Coverage.VerifiedAt.Add(time.Second) }},
		{"coverage valid until", func(c *urfCase) { c.after.Coverage.ValidUntil = c.before.Coverage.ValidUntil.Add(time.Second) }},
		{"reporter dropped", func(c *urfCase) { c.after.Coverage.Reporters = c.after.Coverage.Reporters[:1] }},
		{"reporter added", func(c *urfCase) {
			c.after.Coverage.Reporters = append(c.after.Coverage.Reporters,
				pgusage.Reporter{Chain: urfChain, Incarnation: urfIncB, Node: urfNode, Assignment: urfAsg, Generation: 9, MinAck: 1})
		}},
		{"reporters swapped", func(c *urfCase) {
			r := c.after.Coverage.Reporters
			r[0], r[1] = r[1], r[0]
		}},
		{"reporter generation", func(c *urfCase) { c.after.Coverage.Reporters[0].Generation = 4 }},
		{"reporter identity", func(c *urfCase) { c.after.Coverage.Reporters[1].Node = urfOther }},
		{"floor decreases", func(c *urfCase) { c.after.Coverage.Reporters[1].MinAck = 5 }},
		{"floor unchanged", func(c *urfCase) { c.after.Coverage.Reporters[0].MinAck = 5 }},
		{"floor decreases while other rises", func(c *urfCase) {
			c.after.Coverage.Reporters[0].MinAck = 9
			c.after.Coverage.Reporters[1].MinAck = 5
		}},
		{"no reporters", func(c *urfCase) { gens(c, func(g *UsageGeneration) { g.Coverage.Reporters = nil }) }},
	}
	for _, tc := range cases {
		c := urfFixture()
		tc.mut(&c)
		urfDenied(t, tc.name, c)
	}
}

func TestUsageRefreshObservedMayStayEqual(t *testing.T) {
	c := urfFixture()
	o := c.before.List.Authority.Receipt.Header.Usage.ObservedAt
	c.after.List.Authority.Receipt.Header.Usage.ObservedAt = o
	c.after.Config.Authority.Receipt.Header.Usage.ObservedAt = o
	if _, err := urfRun(c); err != nil {
		t.Errorf("equal observation time refused: %v", err)
	}
	// Only one direction rising is enough.
	d := urfFixture()
	d.each(func(v *handoff.OwnerView) {
		if v.Authority.Receipt.Revision == "10" {
			v.Authority.Receipt.Header.Usage.DownBytes = "7"
			v.Authority.Receipt.Header.Usage.UpBytes = "11"
		}
	})
	if _, err := urfRun(d); err != nil {
		t.Errorf("single-direction increase refused: %v", err)
	}
}

func TestUsageRefreshTokenRedactedAndOpaque(t *testing.T) {
	tok, err := urfRun(urfFixture())
	if err != nil {
		t.Fatal(err)
	}
	rt := reflect.TypeOf(tok)
	for i := 0; i < rt.NumField(); i++ {
		if rt.Field(i).PkgPath == "" {
			t.Errorf("exported field %s", rt.Field(i).Name)
		}
	}
	secrets := []string{"obj-", urfSub, urfAcct, "plain", handoff.JSONRepresentation, "receipt", "version", "reporter", "1000", "cfg-1"}
	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d", "%T"} {
		outs := []string{fmt.Sprintf(f, tok), fmt.Sprintf(f, &tok), fmt.Sprintf(f, []UsageRefresh{tok}), fmt.Sprintf(f, map[string]UsageRefresh{"k": tok})}
		for _, out := range outs {
			if f == "%T" {
				continue
			}
			low := strings.ToLower(out)
			for _, s := range secrets {
				if strings.Contains(low, strings.ToLower(s)) {
					t.Errorf("format %s leaked %q", f, s)
				}
			}
			for _, r := range tok.rows {
				if strings.Contains(out, string(r.before)) || strings.Contains(out, string(r.after)) {
					t.Errorf("format %s leaked row bytes", f)
				}
			}
		}
	}
	// Tokens of different content format identically.
	other := urfFixture()
	other.expected = 2
	other.before.List.ObjectID = "obj-other-list"
	tok2, err := urfRun(other)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%+v", tok) != fmt.Sprintf("%+v", tok2) || fmt.Sprint(tok) != fmt.Sprint(UsageRefresh{}) {
		t.Error("token formatting depends on content")
	}
}

func TestUsageRefreshZeroTokenDenied(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	t0 := urfT0.Add(time.Minute)
	var clockCalls, onlineCalls int
	clock := func() time.Time { clockCalls++; return t0 }
	up := func(context.Context) bool { onlineCalls++; return true }
	// A token straight from refreshRows is not ready and must be refused.
	tok, err := urfRun(urfFixture())
	if err != nil {
		t.Fatal(err)
	}
	if tok.ready {
		t.Fatal("fixture token must stay unready")
	}
	same := new(sql.DB)
	other := new(sql.DB)
	if same == other {
		t.Fatal("pool identities must be distinct")
	}
	store := new(catalog.Store)
	var nilCtx context.Context
	canceled, cc := context.WithCancel(ctx)
	cc()
	cases := []struct {
		name   string
		ctx    context.Context
		auth   *sql.DB
		reader *sql.DB
		store  *catalog.Store
		tok    UsageRefresh
		now    func() time.Time
		online func(context.Context) bool
	}{
		{"zero token", ctx, same, other, store, UsageRefresh{}, clock, up},
		{"unready token", ctx, same, other, store, tok, clock, up},
		{"nil ctx", nilCtx, same, other, store, tok, clock, up},
		{"no deadline", context.Background(), same, other, store, tok, clock, up},
		{"canceled", canceled, same, other, store, tok, clock, up},
		{"same pool", ctx, same, same, store, tok, clock, up},
		{"nil auth", ctx, nil, other, store, tok, clock, up},
		{"nil reader", ctx, same, nil, store, tok, clock, up},
		{"nil store", ctx, same, other, nil, tok, clock, up},
		{"nil now", ctx, same, other, store, tok, nil, up},
		{"nil online", ctx, same, other, store, tok, clock, nil},
	}
	for _, c := range cases {
		clockCalls, onlineCalls = 0, 0
		if err := ActivateUsageRefresh(c.ctx, c.auth, c.reader, c.store, c.tok, c.now, c.online); err != feed.ErrUntrustedSnapshot {
			t.Errorf("%s: %v", c.name, err)
		}
		if clockCalls != 0 || onlineCalls != 0 {
			t.Errorf("%s: callbacks entered clock=%d online=%d, want none", c.name, clockCalls, onlineCalls)
		}
	}
}
