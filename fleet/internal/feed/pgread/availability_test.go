package pgread_test

import (
	"context"
	"database/sql"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// Public API tests for SetProfileAvailability over the scripted synthetic
// driver. Invalid input must be refused before any database call; the mock does
// not model primary keys or serializable isolation (PostgreSQL tests do).

type avCall struct {
	list, config handoff.OwnerView
	cov          pgusage.Coverage
	expected     int64
	profile      string
	target       string
	now          time.Time
}

func avSet(p *feed.Profile, mut func(*feed.Profile)) { mut(p) }

func avProfile(v *handoff.OwnerView, mut func(*feed.Profile)) {
	p := v.Authority.Profiles[ckProfile]
	avSet(&p, mut)
	v.Authority.Profiles[ckProfile] = p
}

// avFixture builds two independent views: ckView with a fixed synthetic
// PROFILE/ALLOW profile, the config a fresh copy with the JSON representation
// and its own object id.
func avFixture() avCall {
	l, cov := ckView()
	c, _ := ckView()
	for _, v := range []*handoff.OwnerView{&l, &c} {
		avProfile(v, func(p *feed.Profile) { p.Kind = "PROFILE"; p.Access = "ALLOW" })
	}
	c.Authority.Receipt.Representation = handoff.JSONRepresentation
	c.ObjectID = "obj-10"
	return avCall{list: l, config: c, cov: cov, expected: 1, profile: ckProfile, target: "UNAVAILABLE", now: ckNow()}
}

func avLive() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Minute)
}

func avRun(t *testing.T, ctx context.Context, db *sql.DB, a avCall) error {
	t.Helper()
	return pgread.SetProfileAvailability(ctx, db, a.list, a.config, a.cov, a.expected, a.profile, a.target, a.now)
}

func avUntouched(t *testing.T, name string, d *stDB) {
	t.Helper()
	if n := d.counts(); n.begins != 0 || n.commits != 0 || len(d.stmts) != 0 {
		t.Errorf("%s: database touched before refusal: %+v, %d statements", name, n, len(d.stmts))
	}
}

func avDenied(t *testing.T, name string, ctx context.Context, a avCall) {
	t.Helper()
	d := &stDB{}
	err := avRun(t, ctx, stOpen(t, d), a)
	if err != feed.ErrUntrustedSnapshot {
		t.Errorf("%s: err %v, want exactly ErrUntrustedSnapshot", name, err)
	}
	avUntouched(t, name, d)
}

func TestProfileAvailabilityValidTransitionReachesSQL(t *testing.T) {
	ctx, cancel := avLive()
	defer cancel()
	d := &stDB{}
	a := avFixture()
	// The scripted driver has no scripted statements: the call must fail closed,
	// but only after opening a transaction (validation passed).
	err := avRun(t, ctx, stOpen(t, d), a)
	if err != feed.ErrUntrustedSnapshot {
		t.Fatalf("err %v, want exactly ErrUntrustedSnapshot", err)
	}
	if n := d.counts(); n.begins == 0 {
		t.Fatal("valid transition never reached the database")
	}
	d.waitRollback(t)
	if n := d.counts(); n.commits != 0 {
		t.Errorf("committed despite unscripted statements: %+v", n)
	}
	// Recovery direction is validated from an UNAVAILABLE before as well.
	r := avFixture()
	r.target = "AVAILABLE"
	avProfile(&r.list, func(p *feed.Profile) { p.Availability = "UNAVAILABLE" })
	avProfile(&r.config, func(p *feed.Profile) { p.Availability = "UNAVAILABLE" })
	r.expected = 2
	d2 := &stDB{}
	if err := avRun(t, ctx, stOpen(t, d2), r); err != feed.ErrUntrustedSnapshot {
		t.Fatalf("recover: err %v", err)
	}
	if d2.counts().begins == 0 {
		t.Error("valid recovery never reached the database")
	}
}

func TestProfileAvailabilityContextRefused(t *testing.T) {
	a := avFixture()
	avDenied(t, "nil context", upNilCtx, a)
	avDenied(t, "unbounded context", context.Background(), a)
	canceled, cancel := context.WithTimeout(context.Background(), time.Minute)
	cancel()
	avDenied(t, "canceled context", canceled, a)
	expired, cancel2 := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer cancel2()
	avDenied(t, "expired context", expired, a)
	ctx, cancel3 := avLive()
	defer cancel3()
	if err := avRun(t, ctx, nil, a); err != feed.ErrUntrustedSnapshot {
		t.Errorf("nil db: %v", err)
	}
}

func TestProfileAvailabilityInputsRefused(t *testing.T) {
	ctx, cancel := avLive()
	defer cancel()
	both := func(a *avCall, f func(*handoff.OwnerView)) { f(&a.list); f(&a.config) }
	cases := []struct {
		name string
		mut  func(a *avCall)
	}{
		{"sequence zero", func(a *avCall) { a.expected = 0 }},
		{"sequence negative", func(a *avCall) { a.expected = -1 }},
		{"sequence max", func(a *avCall) { a.expected = math.MaxInt64 }},
		{"target empty", func(a *avCall) { a.target = "" }},
		{"target lowercase", func(a *avCall) { a.target = "unavailable" }},
		{"target unknown", func(a *avCall) { a.target = "DISABLED" }},
		{"target padded", func(a *avCall) { a.target = "UNAVAILABLE " }},
		{"target equals previous", func(a *avCall) { a.target = "AVAILABLE" }},
		{"profile empty", func(a *avCall) { a.profile = "" }},
		{"profile unknown", func(a *avCall) { a.profile = upOther }},
		{"profile malformed", func(a *avCall) { a.profile = "not-a-uuid" }},
		{"now zero", func(a *avCall) { a.now = time.Time{} }},
		{"now before receipt", func(a *avCall) { a.now = upT0.Add(-time.Second) }},
		{"now after receipt", func(a *avCall) { a.now = upT0.Add(11 * time.Minute) }},
		{"now after coverage", func(a *avCall) { a.cov.ValidUntil = a.now.Add(-time.Second) }},
		{"now before coverage", func(a *avCall) { a.cov.VerifiedAt = a.now.Add(time.Second) }},
		{"entitlement expired", func(a *avCall) {
			e := a.now.Add(-time.Second)
			both(a, func(v *handoff.OwnerView) { v.Authority.Entitlement.ExpiresAt = &e })
		}},
		{"entitlement disabled list", func(a *avCall) { a.list.Authority.Entitlement.Enabled = false }},
		{"entitlement disabled both", func(a *avCall) {
			both(a, func(v *handoff.OwnerView) { v.Authority.Entitlement.Enabled = false })
		}},
		{"nil caller list", func(a *avCall) { a.list.Authority.Caller = nil }},
		{"nil caller config", func(a *avCall) { a.config.Authority.Caller = nil }},
		{"nil receipt list", func(a *avCall) { a.list.Authority.Receipt = nil }},
		{"nil receipt config", func(a *avCall) { a.config.Authority.Receipt = nil }},
		{"zero list view", func(a *avCall) { a.list = handoff.OwnerView{} }},
		{"zero config view", func(a *avCall) { a.config = handoff.OwnerView{} }},
		{"writer offline", func(a *avCall) {
			both(a, func(v *handoff.OwnerView) { v.Authority.Context.WriterOnline = false })
		}},
		{"list is json", func(a *avCall) { a.list.Authority.Receipt.Representation = handoff.JSONRepresentation }},
		{"list representation blank", func(a *avCall) { a.list.Authority.Receipt.Representation = "" }},
		{"config not json", func(a *avCall) { a.config.Authority.Receipt.Representation = "plain" }},
		{"same representation", func(a *avCall) { a.config.Authority.Receipt.Representation = a.list.Authority.Receipt.Representation }},
		{"same object id", func(a *avCall) { a.config.ObjectID = a.list.ObjectID }},
		{"blank object id", func(a *avCall) { a.config.ObjectID = "" }},
		{"foreign account", func(a *avCall) { a.config.Authority.Receipt.AccountID = upOther }},
		{"foreign subscription", func(a *avCall) { a.config.Authority.Receipt.SubscriptionID = upOther }},
		{"foreign caller subscription", func(a *avCall) { a.config.Authority.Caller.SubscriptionID = upOther }},
		{"foreign caller account", func(a *avCall) { a.config.Authority.Caller.AccountID = upOther }},
		{"other bearer revision", func(a *avCall) { a.config.Authority.Caller.BearerRevision = "4" }},
		{"other receipt bearer", func(a *avCall) { a.config.Authority.Receipt.BearerRevision = "4" }},
		{"other revision", func(a *avCall) { a.config.Authority.Receipt.Revision = "10" }},
		{"other header", func(a *avCall) { a.config.Authority.Receipt.Header.QuotaBytes = "999" }},
		{"other as-of", func(a *avCall) { a.config.Authority.Receipt.AsOf = a.config.Authority.Receipt.AsOf.Add(time.Second) }},
		{"other receipt watermark", func(a *avCall) { a.config.Authority.Receipt.AuthorityWatermark = "4" }},
		{"other context watermark", func(a *avCall) { a.config.Authority.Context.CurrentAuthorityWatermark = "6" }},
		{"other entitlement revision", func(a *avCall) { a.config.Authority.Entitlement.EntitlementRevision = "8" }},
		{"other entitlement quota", func(a *avCall) { a.config.Authority.Entitlement.QuotaBytes = "1" }},
		{"other scope", func(a *avCall) {
			avProfile(&a.config, func(p *feed.Profile) { p.Scope.ChainID = upChain2 })
		}},
		{"other fence", func(a *avCall) {
			avProfile(&a.config, func(p *feed.Profile) { p.Fence.DesiredRevision = "2" })
		}},
		{"other config ref", func(a *avCall) {
			avProfile(&a.config, func(p *feed.Profile) { p.ConfigRef = "cfg-2" })
		}},
		{"other binding", func(a *avCall) {
			b := a.config.Authority.Bindings["cfg-1"]
			b.Fence.DesiredRevision = "2"
			a.config.Authority.Bindings["cfg-1"] = b
		}},
		{"extra profile", func(a *avCall) {
			p := a.config.Authority.Profiles[ckProfile]
			a.config.Authority.Profiles[upOther] = p
		}},
		{"missing profile on config", func(a *avCall) { a.config.Authority.Profiles = map[string]feed.Profile{} }},
		{"kind not profile", func(a *avCall) {
			both(a, func(v *handoff.OwnerView) { avProfile(v, func(p *feed.Profile) { p.Kind = "DIRECT" }) })
		}},
		{"access deny", func(a *avCall) {
			both(a, func(v *handoff.OwnerView) { avProfile(v, func(p *feed.Profile) { p.Access = "DENY" }) })
		}},
		{"access public", func(a *avCall) {
			both(a, func(v *handoff.OwnerView) { avProfile(v, func(p *feed.Profile) { p.Access = "PUBLIC" }) })
		}},
		{"protocol not vless", func(a *avCall) {
			both(a, func(v *handoff.OwnerView) { avProfile(v, func(p *feed.Profile) { p.Scope.Protocol = "TROJAN" }) })
		}},
		{"list previous differs", func(a *avCall) {
			avProfile(&a.list, func(p *feed.Profile) { p.Availability = "UNAVAILABLE" })
		}},
		{"config previous differs", func(a *avCall) {
			avProfile(&a.config, func(p *feed.Profile) { p.Availability = "UNAVAILABLE" })
		}},
		{"previous unknown", func(a *avCall) {
			both(a, func(v *handoff.OwnerView) { avProfile(v, func(p *feed.Profile) { p.Availability = "MAYBE" }) })
		}},
		{"previous empty", func(a *avCall) {
			both(a, func(v *handoff.OwnerView) { avProfile(v, func(p *feed.Profile) { p.Availability = "" }) })
		}},
		{"recover from available", func(a *avCall) { a.target = "AVAILABLE" }},
	}
	for _, c := range cases {
		a := avFixture()
		c.mut(&a)
		avDenied(t, c.name, ctx, a)
	}
	// Control: the unmodified fixture is not refused before the database.
	d := &stDB{}
	_ = avRun(t, ctx, stOpen(t, d), avFixture())
	if d.counts().begins == 0 {
		t.Error("control fixture refused before SQL")
	}
}

func TestProfileAvailabilityDoesNotMutateInputs(t *testing.T) {
	ctx, cancel := avLive()
	defer cancel()
	a, want := avFixture(), avFixture()
	d := &stDB{}
	_ = avRun(t, ctx, stOpen(t, d), a)
	if !reflect.DeepEqual(a, want) {
		t.Error("valid call mutated its inputs")
	}
	bad, wantBad := avFixture(), avFixture()
	bad.target = "AVAILABLE"
	wantBad.target = "AVAILABLE"
	if err := avRun(t, ctx, stOpen(t, &stDB{}), bad); err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(bad, wantBad) {
		t.Error("refused call mutated its inputs")
	}
}

func TestProfileAvailabilitySharedMapAlias(t *testing.T) {
	ctx, cancel := avLive()
	defer cancel()
	// Control: independent maps, profile stays as supplied.
	a := avFixture()
	_ = avRun(t, ctx, stOpen(t, &stDB{}), a)
	if got := a.list.Authority.Profiles[ckProfile].Availability; got != "AVAILABLE" {
		t.Fatalf("control list availability %q", got)
	}
	// The same map supplied to both views must never be edited in place to
	// represent the AFTER state, nor poison either view.
	s := avFixture()
	s.config.Authority.Profiles = s.list.Authority.Profiles
	s.config.Authority.Bindings = s.list.Authority.Bindings
	before := s.list.Authority.Profiles[ckProfile]
	bind := s.list.Authority.Bindings["cfg-1"]
	d := &stDB{}
	if err := avRun(t, ctx, stOpen(t, d), s); err != feed.ErrUntrustedSnapshot {
		t.Fatalf("aliased maps: %v", err)
	}
	if !reflect.DeepEqual(s.list.Authority.Profiles[ckProfile], before) ||
		!reflect.DeepEqual(s.config.Authority.Profiles[ckProfile], before) ||
		!reflect.DeepEqual(s.list.Authority.Bindings["cfg-1"], bind) || len(s.list.Authority.Profiles) != 1 {
		t.Error("shared map was mutated")
	}
	if s.list.Authority.Profiles[ckProfile].Availability != "AVAILABLE" {
		t.Error("before view rewritten to target")
	}
}
