package sub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	profile "github.com/coinman-dev/3ax-ui/v2/managed/profile"
)

// Synthetic data only. Failure messages are static and never print values.

var pairBase = time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)

type pairClock struct {
	mu   sync.Mutex
	t    time.Time
	hook func() // optional; runs on every adapter clock read, outside the lock
}

func (c *pairClock) now() time.Time {
	c.mu.Lock()
	v, h := c.t, c.hook
	c.mu.Unlock()
	if h != nil {
		h()
	}
	return v
}

func pairSetHook(a *profile.Adapter, h func()) {
	c, _ := pairClocks.Load(a)
	cl := c.(*pairClock)
	cl.mu.Lock()
	cl.hook = h
	cl.mu.Unlock()
}

func (c *pairClock) set(v time.Time) {
	c.mu.Lock()
	c.t = v
	c.mu.Unlock()
}

var pairClocks sync.Map // *profile.Adapter -> *pairClock

func pairSetClock(a *profile.Adapter, v time.Time) {
	c, _ := pairClocks.Load(a)
	c.(*pairClock).set(v)
}

type pairRuntime struct {
	staged, applied profile.Attempt
	access          profile.Access
	digest          string
}

func (r *pairRuntime) Disable(profile.RealScope, profile.ProfileScope) {
	r.staged, r.applied, r.access = profile.Attempt{}, profile.Attempt{}, ""
}

func (r *pairRuntime) StageDisabled(a profile.Attempt) error { r.staged = a; return nil }

func (r *pairRuntime) Apply(a profile.Attempt, in profile.Intent) error {
	if r.staged != a {
		return errors.New("not staged")
	}
	r.applied, r.access = a, in.Access
	return nil
}

func (r *pairRuntime) outcome(now func() time.Time) profile.Outcome {
	return profile.Outcome{Attempt: r.applied, Access: r.access, EnforcementVerified: true,
		RuntimeDigest: r.digest, VerifiedAt: now()}
}

func (r *pairRuntime) Verify(a profile.Attempt, now func() time.Time) (profile.Outcome, error) {
	if r.applied != a {
		return profile.Outcome{}, errors.New("not applied")
	}
	return r.outcome(now), nil
}

func (r *pairRuntime) Activate(a profile.Attempt, now func() time.Time) (profile.Outcome, error) {
	if r.applied != a || r.access != profile.Allow {
		return profile.Outcome{}, errors.New("bad activation")
	}
	return r.outcome(now), nil
}

// pairUUID is a deterministic synthetic UUID of the given version, distinct per kind and label.
func pairUUID(kind int, lab uint64, version int) string {
	return fmt.Sprintf("%08x-0000-%d000-8000-%012x", 0x1000+kind, version, lab)
}

func pairLabel(label string) (uint64, string) {
	if label == "A" {
		return uint64('a'), "DEFAULT"
	}
	return uint64('b'), "ROUTE"
}

func pairBuild(t *testing.T, label, protocol string, negotiated bool, access profile.Access) (*profile.Adapter, PairApproval, PairMaterial, func() time.Time) {
	t.Helper()
	lab, role := pairLabel(label)
	low := strings.ToLower(label)
	real := profile.RealScope{NodeID: pairUUID(1, lab, 4), ChainID: pairUUID(2, lab, 4),
		AssignmentID: pairUUID(3, lab, 4), Generation: "3", AgentIncarnation: pairUUID(4, lab, 4),
		Role: "REAL", Status: "ASSIGNED"}
	scope := profile.ProfileScope{ProfileID: pairUUID(5, lab, 4), SubscriptionID: pairUUID(9, 0, 4),
		ChainID: real.ChainID, Protocol: protocol, Role: role}
	key := profile.Key{Real: real, Scope: scope, OperationID: pairUUID(6, lab, 7), DesiredRevision: "11",
		DocumentRevision: "12", TopologyRevision: "13", ProfileGeneration: "14",
		EntitlementRevision: "15", RevocationRevision: "16"}
	intent := profile.Intent{Key: key, Access: access, EntitlementSubscriptionID: scope.SubscriptionID,
		Enabled: true, IssuedAt: pairBase.Add(-time.Hour), ValidUntil: pairBase.Add(time.Hour)}
	binding := profile.ConfigBinding{}
	if access == profile.Allow {
		binding = profile.ConfigBinding{Key: key, ConfigRef: pairUUID(7, lab, 7)}
	}
	clock := &pairClock{t: pairBase.Add(-10 * time.Minute)}
	rt := &pairRuntime{digest: "runtime-" + low + ".example"}
	a, err := profile.NewAdapter(real, scope, negotiated, rt, clock.now)
	if err != nil {
		t.Fatal("fixture adapter")
	}
	if a.Stage(intent, binding) != nil || a.Apply(key) != nil {
		t.Fatal("fixture stage")
	}
	ack, err := a.Verify(key)
	if err != nil {
		t.Fatal("fixture verify")
	}
	clock.set(pairBase)
	pairClocks.Store(a, clock)
	t.Cleanup(func() { pairClocks.Delete(a) })

	port, fp, display := 443, "chrome", "Synthetic Edge A"
	var alpn []string
	if label != "A" {
		port, fp, display, alpn = 8443, "firefox", "Édge Synthétique B", []string{"h2", "http/1.1"}
	}
	approval := PairApproval{Binding: binding, Ack: ack, PublicEntryRef: "entry-" + low + ".example",
		PublishedRevision: "7", EdgeHost: "edge-" + low + ".example", DisplayName: display, EdgePort: port,
		VerifiedAt: pairBase.Add(-5 * time.Minute), ValidUntil: pairBase.Add(30 * time.Minute)}
	material := PairMaterial{Approval: approval, ClientID: "a" + pairUUID(8, lab, 4)[1:], ServerName: "tls-" + low + ".example",
		Fingerprint: fp, ALPN: alpn}
	return a, approval, material, clock.now
}

func pairTestFixture(t *testing.T, label string) (*profile.Adapter, PairApproval, PairMaterial, func() time.Time) {
	t.Helper()
	return pairBuild(t, label, "VLESS", true, profile.Allow)
}

func pairCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func pairCounting(m PairMaterial, calls *int32) PairSource {
	return func(context.Context, PairApproval) (PairMaterial, error) {
		atomic.AddInt32(calls, 1)
		return m, nil
	}
}

func pairSeq(vals ...time.Time) func() time.Time {
	var n int32
	return func() time.Time {
		i := int(atomic.AddInt32(&n, 1)) - 1
		if i >= len(vals) {
			i = len(vals) - 1
		}
		return vals[i]
	}
}

func pairDenied(t *testing.T, name string, pair ProfilePair, err error) {
	t.Helper()
	if err != ErrManagedPair || pair != (ProfilePair{}) || err.Error() != "managed profile unavailable" {
		t.Fatalf("%s: not denied with zero pair and fixed error", name)
	}
}

func pairRejects(t *testing.T, name string, label string, mutA func(*PairApproval), mutM func(*PairMaterial), wantLoads int32) {
	t.Helper()
	a, ap, m, now := pairTestFixture(t, label)
	if mutA != nil {
		mutA(&ap)
		m.Approval = ap
	}
	if mutM != nil {
		mutM(&m)
	}
	var calls int32
	pair, err := PrepareManagedPair(pairCtx(t), a, ap, pairCounting(m, &calls), now)
	pairDenied(t, name, pair, err)
	if atomic.LoadInt32(&calls) != wantLoads {
		t.Fatalf("%s: unexpected lookup count", name)
	}
}

func pairAssertLink(t *testing.T, link string, ap PairApproval, m PairMaterial) {
	t.Helper()
	if link == "" || strings.ContainsAny(link, "\r\n \t") {
		t.Fatal("link shape")
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "vless" || u.User == nil || u.User.Username() != m.ClientID ||
		u.Hostname() != ap.EdgeHost || u.Port() != strconv.Itoa(ap.EdgePort) {
		t.Fatal("link destination or identity")
	}
	q := u.Query()
	if q.Get("type") != "tcp" || q.Get("security") != "tls" || q.Get("sni") != m.ServerName || q.Get("fp") != m.Fingerprint {
		t.Fatal("link transport")
	}
	if _, has := q["encryption"]; has {
		t.Fatal("link encryption param")
	}
	if len(m.ALPN) == 0 {
		if _, has := q["alpn"]; has {
			t.Fatal("link alpn present")
		}
	} else if q.Get("alpn") != strings.Join(m.ALPN, ",") {
		t.Fatal("link alpn")
	}
	if !strings.Contains(u.Fragment, ap.DisplayName) {
		t.Fatal("link label")
	}
}

func pairCheckJSON(t *testing.T, raw string, ap PairApproval, m PairMaterial) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	var obj map[string]any
	if dec.Decode(&obj) != nil {
		t.Fatal("json decode")
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		t.Fatal("json not a single object")
	}
	outs, _ := obj["outbounds"].([]any)
	var proxy map[string]any
	for _, o := range outs {
		if om, ok := o.(map[string]any); ok && om["protocol"] == "vless" {
			if proxy != nil {
				t.Fatal("json multiple proxies")
			}
			proxy = om
		}
	}
	if proxy == nil {
		t.Fatal("json proxy missing")
	}
	settings, _ := proxy["settings"].(map[string]any)
	vnext, _ := settings["vnext"].([]any)
	if len(vnext) != 1 {
		t.Fatal("json vnext")
	}
	node, _ := vnext[0].(map[string]any)
	users, _ := node["users"].([]any)
	if len(users) != 1 {
		t.Fatal("json users")
	}
	user, _ := users[0].(map[string]any)
	if node["address"] != ap.EdgeHost || node["port"] != float64(ap.EdgePort) || user["id"] != m.ClientID {
		t.Fatal("json destination or identity")
	}
	ss, _ := proxy["streamSettings"].(map[string]any)
	tls, _ := ss["tlsSettings"].(map[string]any)
	if ss["network"] != "tcp" || ss["security"] != "tls" || tls["serverName"] != m.ServerName || tls["fingerprint"] != m.Fingerprint {
		t.Fatal("json transport")
	}
	if len(m.ALPN) == 0 {
		if tls["alpn"] != nil {
			t.Fatal("json alpn not null")
		}
	} else {
		got, _ := tls["alpn"].([]any)
		if len(got) != len(m.ALPN) {
			t.Fatal("json alpn")
		}
		for i := range got {
			if got[i] != m.ALPN[i] {
				t.Fatal("json alpn order")
			}
		}
	}
}

func TestManagedPairSuccess(t *testing.T) {
	for _, label := range []string{"A", "B"} {
		a, ap, m, now := pairTestFixture(t, label)
		var calls int32
		pair, err := PrepareManagedPair(pairCtx(t), a, ap, pairCounting(m, &calls), now)
		if err != nil || atomic.LoadInt32(&calls) != 1 || pair.Approval != ap {
			t.Fatal("success shape")
		}
		pairAssertLink(t, pair.Link, ap, m)
		pairCheckJSON(t, pair.JSON, ap, m)
	}
}

func TestManagedPairFixtureDomainsDistinct(t *testing.T) {
	_, ap, m, _ := pairTestFixture(t, "A")
	_, bp, n, _ := pairTestFixture(t, "B")
	if ap.Binding.Key.Scope.Role != "DEFAULT" || bp.Binding.Key.Scope.Role != "ROUTE" ||
		ap.Binding.Key.Scope.SubscriptionID != bp.Binding.Key.Scope.SubscriptionID ||
		ap.Binding.Key.Scope.ProfileID == bp.Binding.Key.Scope.ProfileID ||
		ap.Binding.Key.Real.AssignmentID == bp.Binding.Key.Real.AssignmentID ||
		ap.Binding.Key.Scope.ChainID == bp.Binding.Key.Scope.ChainID ||
		ap.Ack.RuntimeDigest == bp.Ack.RuntimeDigest || m.ClientID == n.ClientID ||
		ap.PublicEntryRef == bp.PublicEntryRef || ap.EdgeHost == bp.EdgeHost {
		t.Fatal("fixture labels not distinct")
	}
}

func TestManagedPairInvalidApprovalsBeforeLoad(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	cases := []struct {
		name string
		mut  func(*PairApproval)
	}{
		{"entry blank", func(p *PairApproval) { p.PublicEntryRef = "" }},
		{"entry spaces", func(p *PairApproval) { p.PublicEntryRef = "   " }},
		{"entry inner space", func(p *PairApproval) { p.PublicEntryRef = "a b" }},
		{"entry control", func(p *PairApproval) { p.PublicEntryRef = "a\x01b" }},
		{"entry newline", func(p *PairApproval) { p.PublicEntryRef = "a\nb" }},
		{"rev empty", func(p *PairApproval) { p.PublishedRevision = "" }},
		{"rev leading zero", func(p *PairApproval) { p.PublishedRevision = "01" }},
		{"rev negative", func(p *PairApproval) { p.PublishedRevision = "-1" }},
		{"rev plus", func(p *PairApproval) { p.PublishedRevision = "+1" }},
		{"rev exp", func(p *PairApproval) { p.PublishedRevision = "1e3" }},
		{"rev unicode digit", func(p *PairApproval) { p.PublishedRevision = "\u0661" }},
		{"rev too long", func(p *PairApproval) { p.PublishedRevision = "1" + strings.Repeat("0", 128) }},
		{"host upper", func(p *PairApproval) { p.EdgeHost = "Edge-a.example" }},
		{"host ipv4", func(p *PairApproval) { p.EdgeHost = "192.0.2.1" }},
		{"host ipv6", func(p *PairApproval) { p.EdgeHost = "::1" }},
		{"host single label", func(p *PairApproval) { p.EdgeHost = "edge" }},
		{"host numeric tld", func(p *PairApproval) { p.EdgeHost = "edge.123" }},
		{"host localhost", func(p *PairApproval) { p.EdgeHost = "localhost" }},
		{"host localhost sub", func(p *PairApproval) { p.EdgeHost = "a.localhost" }},
		{"host trailing dot", func(p *PairApproval) { p.EdgeHost = "edge.example." }},
		{"host colon", func(p *PairApproval) { p.EdgeHost = "edge.example:443" }},
		{"host space", func(p *PairApproval) { p.EdgeHost = "edge .example" }},
		{"host control", func(p *PairApproval) { p.EdgeHost = "edge\n.example" }},
		{"host empty label", func(p *PairApproval) { p.EdgeHost = "a..example" }},
		{"host leading hyphen", func(p *PairApproval) { p.EdgeHost = "-a.example" }},
		{"host trailing hyphen", func(p *PairApproval) { p.EdgeHost = "a-.example" }},
		{"host underscore", func(p *PairApproval) { p.EdgeHost = "a_b.example" }},
		{"host non ascii", func(p *PairApproval) { p.EdgeHost = "é.example" }},
		{"host label 64", func(p *PairApproval) { p.EdgeHost = long(64) + ".example" }},
		{"host 254", func(p *PairApproval) {
			p.EdgeHost = long(63) + "." + long(63) + "." + long(63) + "." + long(62)
		}},
		{"port zero", func(p *PairApproval) { p.EdgePort = 0 }},
		{"port negative", func(p *PairApproval) { p.EdgePort = -1 }},
		{"port high", func(p *PairApproval) { p.EdgePort = 65536 }},
		{"name empty", func(p *PairApproval) { p.DisplayName = "" }},
		{"name blank", func(p *PairApproval) { p.DisplayName = " \t " }},
		{"name untrimmed", func(p *PairApproval) { p.DisplayName = " x" }},
		{"name control", func(p *PairApproval) { p.DisplayName = "a\nb" }},
		{"name invalid utf8", func(p *PairApproval) { p.DisplayName = "a\xffb" }},
		{"name long", func(p *PairApproval) { p.DisplayName = long(257) }},
		{"verified zero", func(p *PairApproval) { p.VerifiedAt = time.Time{} }},
		{"until zero", func(p *PairApproval) { p.ValidUntil = time.Time{} }},
		{"verified non utc", func(p *PairApproval) { p.VerifiedAt = p.VerifiedAt.In(time.FixedZone("x", 3600)) }},
		{"until non utc", func(p *PairApproval) { p.ValidUntil = p.ValidUntil.In(time.FixedZone("x", 3600)) }},
		{"verified zero offset zone", func(p *PairApproval) { p.VerifiedAt = p.VerifiedAt.In(time.FixedZone("", 0)) }},
		{"until zero offset zone", func(p *PairApproval) { p.ValidUntil = p.ValidUntil.In(time.FixedZone("", 0)) }},
	}
	for _, c := range cases {
		pairRejects(t, c.name, "A", c.mut, nil, 0)
	}
}

func TestManagedPairBoundaryApprovalsAccepted(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	cases := map[string]func(*PairApproval){
		"rev zero":   func(p *PairApproval) { p.PublishedRevision = "0" },
		"rev 128":    func(p *PairApproval) { p.PublishedRevision = "1" + strings.Repeat("0", 127) },
		"label 63":   func(p *PairApproval) { p.EdgeHost = long(63) + ".example" },
		"host 253":   func(p *PairApproval) { p.EdgeHost = long(63) + "." + long(63) + "." + long(63) + "." + long(61) },
		"port 1":     func(p *PairApproval) { p.EdgePort = 1 },
		"port 65535": func(p *PairApproval) { p.EdgePort = 65535 },
		"name 256":   func(p *PairApproval) { p.DisplayName = long(256) },
		"hyphen":     func(p *PairApproval) { p.EdgeHost = "a-b.example" },
	}
	for name, mut := range cases {
		a, ap, m, now := pairTestFixture(t, "A")
		mut(&ap)
		m.Approval = ap
		pair, err := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now)
		if err != nil || pair.Approval != ap {
			t.Fatalf("%s: boundary refused", name)
		}
	}
}

func TestManagedPairWrongAckAndBinding(t *testing.T) {
	acks := map[string]func(*PairApproval){
		"digest":     func(p *PairApproval) { p.Ack.RuntimeDigest = "runtime-x.example" },
		"status":     func(p *PairApproval) { p.Ack.Status = "PENDING" },
		"access":     func(p *PairApproval) { p.Ack.EffectiveAccess = profile.Deny },
		"operation":  func(p *PairApproval) { p.Ack.OperationID = pairUUID(6, 9, 7) },
		"verifiedAt": func(p *PairApproval) { p.Ack.VerifiedAt = p.Ack.VerifiedAt.Add(time.Nanosecond) },
		"desired":    func(p *PairApproval) { p.Ack.DesiredRevision = "99" },
		"applied":    func(p *PairApproval) { p.Ack.AppliedGeneration = "99" },
		"chain":      func(p *PairApproval) { p.Ack.ChainID = pairUUID(2, 9, 4) },
		"profileGen": func(p *PairApproval) { p.Ack.AppliedProfileGeneration = "99" },
		"zero":       func(p *PairApproval) { p.Ack = profile.ProfileAck{} },
	}
	for name, mut := range acks {
		pairRejects(t, "ack "+name, "A", mut, nil, 0)
	}
	_, bp, _, _ := pairTestFixture(t, "B")
	bindings := map[string]func(*PairApproval){
		"zero":       func(p *PairApproval) { p.Binding = profile.ConfigBinding{} },
		"ref":        func(p *PairApproval) { p.Binding.ConfigRef = pairUUID(7, 9, 7) },
		"ref empty":  func(p *PairApproval) { p.Binding.ConfigRef = "" },
		"operation":  func(p *PairApproval) { p.Binding.Key.OperationID = pairUUID(6, 9, 7) },
		"generation": func(p *PairApproval) { p.Binding.Key.ProfileGeneration = "99" },
		"real gen":   func(p *PairApproval) { p.Binding.Key.Real.Generation = "99" },
		"profile":    func(p *PairApproval) { p.Binding.Key.Scope.ProfileID = pairUUID(5, 9, 4) },
		"role":       func(p *PairApproval) { p.Binding.Key.Scope.Role = "ROUTE" },
		"foreign":    func(p *PairApproval) { p.Binding = bp.Binding },
		"foreign ack": func(p *PairApproval) {
			p.Binding, p.Ack = bp.Binding, bp.Ack
		},
	}
	for name, mut := range bindings {
		pairRejects(t, "binding "+name, "A", mut, nil, 0)
	}
}

func TestManagedPairUnsupportedProfiles(t *testing.T) {
	type tc struct {
		name, proto string
		negotiated  bool
		access      profile.Access
	}
	for _, c := range []tc{{"awg", "AWG", true, profile.Allow}, {"wg", "WG", true, profile.Allow},
		{"not negotiated", "VLESS", false, profile.Allow}, {"deny", "VLESS", true, profile.Deny}} {
		a, ap, m, now := pairBuild(t, "A", c.proto, c.negotiated, c.access)
		var calls int32
		pair, err := PrepareManagedPair(pairCtx(t), a, ap, pairCounting(m, &calls), now)
		pairDenied(t, c.name, pair, err)
		if calls != 0 {
			t.Fatalf("%s: lookup performed", c.name)
		}
	}
}

func TestManagedPairNilDependenciesAndContext(t *testing.T) {
	a, ap, m, now := pairTestFixture(t, "A")
	var calls int32
	load := pairCounting(m, &calls)
	var nilCtx context.Context
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	cases := []struct {
		name string
		run  func() (ProfilePair, error)
	}{
		{"nil ctx", func() (ProfilePair, error) { return PrepareManagedPair(nilCtx, a, ap, load, now) }},
		{"canceled", func() (ProfilePair, error) { return PrepareManagedPair(canceled, a, ap, load, now) }},
		{"deadline", func() (ProfilePair, error) { return PrepareManagedPair(expired, a, ap, load, now) }},
		{"nil adapter", func() (ProfilePair, error) { return PrepareManagedPair(pairCtx(t), nil, ap, load, now) }},
		{"nil load", func() (ProfilePair, error) { return PrepareManagedPair(pairCtx(t), a, ap, nil, now) }},
		{"nil now", func() (ProfilePair, error) { return PrepareManagedPair(pairCtx(t), a, ap, load, nil) }},
	}
	for _, c := range cases {
		pair, err := c.run()
		pairDenied(t, c.name, pair, err)
	}
	if calls != 0 {
		t.Fatal("lookup performed for invalid call")
	}
}

func TestManagedPairTimeWindow(t *testing.T) {
	type tc struct {
		name string
		now  func() time.Time
		ok   bool
	}
	_, ap, _, _ := pairTestFixture(t, "A")
	cases := []tc{
		{"at verified", pairSeq(ap.VerifiedAt), true},
		{"just before until", pairSeq(ap.ValidUntil.Add(-time.Nanosecond)), true},
		{"non utc clock", pairSeq(pairBase.In(time.FixedZone("x", 7200))), true},
		{"forward second", pairSeq(pairBase, pairBase.Add(time.Second)), true},
		{"at until", pairSeq(ap.ValidUntil), false},
		{"after until", pairSeq(ap.ValidUntil.Add(time.Hour)), false},
		{"before approval", pairSeq(ap.VerifiedAt.Add(-time.Nanosecond)), false},
		{"before ack", pairSeq(ap.Ack.VerifiedAt.Add(-time.Nanosecond)), false},
		{"zero clock", pairSeq(time.Time{}), false},
		{"rollback second", pairSeq(pairBase, pairBase.Add(-time.Second)), false},
		{"expires second", pairSeq(pairBase, ap.ValidUntil), false},
		{"zero second", pairSeq(pairBase, time.Time{}), false},
	}
	for _, c := range cases {
		a, ap, m, _ := pairTestFixture(t, "A")
		pair, err := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, c.now)
		if c.ok {
			if err != nil || pair.Approval != ap {
				t.Fatalf("%s: refused", c.name)
			}
		} else {
			pairDenied(t, c.name, pair, err)
		}
	}
}

func TestManagedPairAdapterExpiryAndRollback(t *testing.T) {
	a, ap, m, now := pairTestFixture(t, "A")
	pairSetClock(a, pairBase.Add(2*time.Hour)) // adapter window expired
	pair, err := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now)
	pairDenied(t, "adapter expired", pair, err)

	a, ap, m, now = pairTestFixture(t, "A")
	pairSetClock(a, ap.Ack.VerifiedAt.Add(-time.Second)) // adapter clock before its own ACK
	pair, err = PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now)
	pairDenied(t, "adapter rollback", pair, err)
}

func TestManagedPairMaterialMustEchoApproval(t *testing.T) {
	_, bp, _, _ := pairTestFixture(t, "B")
	echo := map[string]func(*PairApproval){
		"entry":       func(p *PairApproval) { p.PublicEntryRef = "entry-x.example" },
		"revision":    func(p *PairApproval) { p.PublishedRevision = "8" },
		"edge":        func(p *PairApproval) { p.EdgeHost = "edge-b.example" },
		"name":        func(p *PairApproval) { p.DisplayName = "Other" },
		"port":        func(p *PairApproval) { p.EdgePort = 444 },
		"verified":    func(p *PairApproval) { p.VerifiedAt = p.VerifiedAt.Add(time.Nanosecond) },
		"until":       func(p *PairApproval) { p.ValidUntil = p.ValidUntil.Add(-time.Nanosecond) },
		"ack clock":   func(p *PairApproval) { p.Ack.VerifiedAt = p.Ack.VerifiedAt.Add(-time.Nanosecond) },
		"ack gen":     func(p *PairApproval) { p.Ack.AppliedProfileGeneration = "99" },
		"ack digest":  func(p *PairApproval) { p.Ack.RuntimeDigest = "runtime-x.example" },
		"config ref":  func(p *PairApproval) { p.Binding.ConfigRef = pairUUID(7, 9, 7) },
		"role":        func(p *PairApproval) { p.Binding.Key.Scope.Role = "ROUTE" },
		"real gen":    func(p *PairApproval) { p.Binding.Key.Real.Generation = "4" },
		"foreign all": func(p *PairApproval) { *p = bp },
		"zero":        func(p *PairApproval) { *p = PairApproval{} },
	}
	for name, mut := range echo {
		a, ap, m, now := pairTestFixture(t, "A")
		mut(&m.Approval)
		var calls int32
		pair, err := PrepareManagedPair(pairCtx(t), a, ap, pairCounting(m, &calls), now)
		pairDenied(t, "echo "+name, pair, err)
		if calls != 1 {
			t.Fatalf("echo %s: lookup count", name)
		}
	}
}

func TestManagedPairInvalidMaterial(t *testing.T) {
	cases := map[string]func(*PairMaterial){
		"empty id":        func(m *PairMaterial) { m.ClientID = "" },
		"upper id":        func(m *PairMaterial) { m.ClientID = strings.ToUpper(m.ClientID) },
		"not uuid":        func(m *PairMaterial) { m.ClientID = "not-a-uuid" },
		"v1 id":           func(m *PairMaterial) { m.ClientID = pairUUID(8, 9, 1) },
		"braced id":       func(m *PairMaterial) { m.ClientID = "{" + m.ClientID + "}" },
		"server empty":    func(m *PairMaterial) { m.ServerName = "" },
		"server ip":       func(m *PairMaterial) { m.ServerName = "192.0.2.1" },
		"server upper":    func(m *PairMaterial) { m.ServerName = "Tls.example" },
		"server local":    func(m *PairMaterial) { m.ServerName = "x.localhost" },
		"server single":   func(m *PairMaterial) { m.ServerName = "tls" },
		"server dot":      func(m *PairMaterial) { m.ServerName = "tls.example." },
		"fp safari":       func(m *PairMaterial) { m.Fingerprint = "safari" },
		"fp upper":        func(m *PairMaterial) { m.Fingerprint = "Chrome" },
		"fp empty":        func(m *PairMaterial) { m.Fingerprint = "" },
		"alpn empty":      func(m *PairMaterial) { m.ALPN = []string{} },
		"alpn unknown":    func(m *PairMaterial) { m.ALPN = []string{"h3"} },
		"alpn dup":        func(m *PairMaterial) { m.ALPN = []string{"h2", "h2"} },
		"alpn blank":      func(m *PairMaterial) { m.ALPN = []string{""} },
		"alpn mixed":      func(m *PairMaterial) { m.ALPN = []string{"h2", "h3"} },
		"alpn whitespace": func(m *PairMaterial) { m.ALPN = []string{"h2 "} },
	}
	for _, label := range []string{"A", "B"} {
		_, _, m, _ := pairTestFixture(t, label)
		if strings.ToUpper(m.ClientID) == m.ClientID {
			t.Fatal("fixture id has no lowercase hex letter; upper mutation would be identical")
		}
	}
	for name, mut := range cases {
		pairRejects(t, "material "+name, "A", nil, mut, 1)
	}
}

func TestManagedPairALPNVariants(t *testing.T) {
	for _, alpn := range [][]string{nil, {"h2"}, {"http/1.1"}, {"http/1.1", "h2"}, {"h2", "http/1.1"}} {
		a, ap, m, now := pairTestFixture(t, "A")
		m.ALPN = alpn
		pair, err := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now)
		if err != nil {
			t.Fatal("supported alpn refused")
		}
		pairAssertLink(t, pair.Link, ap, m)
		pairCheckJSON(t, pair.JSON, ap, m)
	}
	for _, fp := range []string{"firefox", "chrome"} {
		a, ap, m, now := pairTestFixture(t, "A")
		m.Fingerprint = fp
		pair, err := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now)
		if err != nil {
			t.Fatal("supported fingerprint refused")
		}
		pairAssertLink(t, pair.Link, ap, m)
	}
}

func TestManagedPairCallbackFailures(t *testing.T) {
	const secret = "synthetic-secret-token"
	a, ap, m, now := pairTestFixture(t, "A")
	ok := func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }
	run := func(name string, a *profile.Adapter, load PairSource, now func() time.Time, ctx context.Context) {
		t.Helper()
		var pair ProfilePair
		var err error
		func() {
			defer func() {
				if recover() != nil {
					t.Fatalf("%s: panic escaped", name)
				}
			}()
			pair, err = PrepareManagedPair(ctx, a, ap, load, now)
		}()
		pairDenied(t, name, pair, err)
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Fatalf("%s: error exposes data", name)
		}
	}
	run("load error", a, func(context.Context, PairApproval) (PairMaterial, error) {
		return PairMaterial{}, errors.New(secret)
	}, now, pairCtx(t))
	run("load error with material", a, func(context.Context, PairApproval) (PairMaterial, error) {
		return m, errors.New(secret)
	}, now, pairCtx(t))
	run("load panic", a, func(context.Context, PairApproval) (PairMaterial, error) { panic(secret) }, now, pairCtx(t))
	run("load zero", a, func(context.Context, PairApproval) (PairMaterial, error) { return PairMaterial{}, nil }, now, pairCtx(t))
	run("now panic", a, ok, func() time.Time { panic(secret) }, pairCtx(t))
	run("now panics second", a, ok, func() func() time.Time {
		var n int32
		return func() time.Time {
			if atomic.AddInt32(&n, 1) > 1 {
				panic(secret)
			}
			return pairBase
		}
	}(), pairCtx(t))

	cctx, cancel := context.WithCancel(pairCtx(t))
	run("cancel during load", a, func(context.Context, PairApproval) (PairMaterial, error) {
		cancel()
		return m, nil
	}, now, cctx)

	a2, ap2, m2, now2 := pairTestFixture(t, "A")
	ap, m = ap2, m2
	run("retire during load", a2, func(context.Context, PairApproval) (PairMaterial, error) {
		a2.Retire()
		return m2, nil
	}, now2, pairCtx(t))
	if _, err := a2.Export(ap2.Binding.Key); err == nil {
		t.Fatal("retired adapter exports")
	}

	a3, ap3, m3, now3 := pairTestFixture(t, "A")
	ap = ap3
	run("adapter expires during load", a3, func(context.Context, PairApproval) (PairMaterial, error) {
		pairSetClock(a3, pairBase.Add(2*time.Hour))
		return m3, nil
	}, now3, pairCtx(t))

	a4, ap4, m4, now4 := pairTestFixture(t, "A")
	ap = ap4
	run("approval expires during load", a4, func(context.Context, PairApproval) (PairMaterial, error) {
		pairSetClock(a4, ap4.ValidUntil)
		return m4, nil
	}, now4, pairCtx(t))

	a5, ap5, m5, _ := pairTestFixture(t, "A")
	ap = ap5
	var n int32
	run("retire during clock", a5, func(context.Context, PairApproval) (PairMaterial, error) { return m5, nil }, func() time.Time {
		if atomic.AddInt32(&n, 1) > 1 {
			a5.Retire()
		}
		return pairBase
	}, pairCtx(t))
}

func TestManagedPairCancelInsideAdapterExport(t *testing.T) {
	cases := []struct {
		name      string
		extCalls  int32 // external clock calls made when the adapter export runs
		wantLoads int32 // loads already done (and expected in total) at that point
	}{
		{"first export", 1, 0},
		{"final export", 2, 1},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			a, ap, m, _ := pairTestFixture(t, "A")
			ctx, cancel := context.WithCancel(pairCtx(t))
			defer cancel()
			// Separate clock for Prepare; it is NOT the adapter's internal clock.
			var ext, loads, fired int32
			now := func() time.Time {
				atomic.AddInt32(&ext, 1)
				return pairBase
			}
			// The adapter clock only runs inside Adapter.Export.
			pairSetHook(a, func() {
				if atomic.LoadInt32(&ext) == c.extCalls && atomic.LoadInt32(&loads) == c.wantLoads &&
					atomic.AddInt32(&fired, 1) == 1 {
					cancel()
				}
			})
			load := func(context.Context, PairApproval) (PairMaterial, error) {
				atomic.AddInt32(&loads, 1)
				return m, nil
			}
			pair, err := PrepareManagedPair(ctx, a, ap, load, now)
			pairDenied(t, c.name, pair, err)
			if atomic.LoadInt32(&fired) != 1 {
				t.Fatal("cancel hook did not fire inside the targeted export")
			}
			if atomic.LoadInt32(&loads) != c.wantLoads {
				t.Fatal("unexpected number of loads")
			}
		})
	}
}

func TestManagedPairNoLocksHeldAcrossCallbacks(t *testing.T) {
	a, ap, m, _ := pairTestFixture(t, "A")
	var inLoad, inNow int32
	clock := func() time.Time {
		if _, err := a.Export(ap.Binding.Key); err == nil {
			atomic.AddInt32(&inNow, 1)
		}
		return pairBase
	}
	load := func(context.Context, PairApproval) (PairMaterial, error) {
		if _, err := a.Export(ap.Binding.Key); err == nil {
			atomic.AddInt32(&inLoad, 1)
		}
		return m, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := PrepareManagedPair(pairCtx(t), a, ap, load, clock)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil || atomic.LoadInt32(&inLoad) != 1 || atomic.LoadInt32(&inNow) == 0 {
			t.Fatal("callbacks could not use adapter")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("callback blocked by held lock")
	}
}

func TestManagedPairLoaderReceivesApprovalOnce(t *testing.T) {
	a, ap, m, now := pairTestFixture(t, "B")
	var calls int32
	load := func(ctx context.Context, got PairApproval) (PairMaterial, error) {
		atomic.AddInt32(&calls, 1)
		if got != ap || ctx.Err() != nil {
			return PairMaterial{}, errors.New("unexpected")
		}
		if _, ok := ctx.Deadline(); !ok {
			return PairMaterial{}, errors.New("unbounded")
		}
		return m, nil
	}
	if _, err := PrepareManagedPair(pairCtx(t), a, ap, load, now); err != nil || calls != 1 {
		t.Fatal("loader contract")
	}
}

func TestManagedPairConcurrencyIsolation(t *testing.T) {
	type slot struct {
		a    *profile.Adapter
		ap   PairApproval
		m    PairMaterial
		now  func() time.Time
		pair ProfilePair
		err  error
	}
	var slots []*slot
	for _, label := range []string{"A", "B"} {
		a, ap, m, now := pairTestFixture(t, label)
		for i := 0; i < 8; i++ {
			slots = append(slots, &slot{a: a, ap: ap, m: m, now: now})
		}
	}
	ctx := pairCtx(t)
	var wg sync.WaitGroup
	for _, s := range slots {
		wg.Add(1)
		go func(s *slot) {
			defer wg.Done()
			m := s.m
			if m.ALPN != nil {
				m.ALPN = append([]string(nil), m.ALPN...)
			}
			s.pair, s.err = PrepareManagedPair(ctx, s.a, s.ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, s.now)
		}(s)
	}
	wg.Wait()
	for _, s := range slots {
		if s.err != nil || s.pair.Approval != s.ap {
			t.Fatal("concurrent call failed")
		}
		pairAssertLink(t, s.pair.Link, s.ap, s.m)
		pairCheckJSON(t, s.pair.JSON, s.ap, s.m)
		for _, o := range slots {
			if o.m.ClientID != s.m.ClientID && (strings.Contains(s.pair.Link, o.m.ClientID) || strings.Contains(s.pair.JSON, o.m.ClientID)) {
				t.Fatal("cross-label leakage")
			}
		}
	}
}

func TestManagedPairInputsUnchanged(t *testing.T) {
	a, ap, m, now := pairTestFixture(t, "B")
	apCopy, mCopy := ap, m
	mCopy.ALPN = append([]string(nil), m.ALPN...)
	ackBefore, err := a.Export(ap.Binding.Key)
	if err != nil {
		t.Fatal("export")
	}
	if _, err := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now); err != nil {
		t.Fatal("prepare")
	}
	ackAfter, err := a.Export(ap.Binding.Key)
	if err != nil || ap != apCopy || !reflect.DeepEqual(m, mCopy) || ackBefore != ackAfter {
		t.Fatal("inputs changed")
	}
	// A retry with the same inputs is deterministic.
	p1, e1 := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now)
	p2, e2 := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now)
	if e1 != nil || e2 != nil || p1 != p2 {
		t.Fatal("not deterministic")
	}
}

func TestManagedPairRedaction(t *testing.T) {
	a, ap, m, now := pairTestFixture(t, "A")
	pair, err := PrepareManagedPair(pairCtx(t), a, ap, func(context.Context, PairApproval) (PairMaterial, error) { return m, nil }, now)
	if err != nil {
		t.Fatal("prepare")
	}
	secrets := []string{m.ClientID, pair.Link, pair.JSON, ap.EdgeHost, m.ServerName, ap.Binding.ConfigRef,
		ap.Ack.RuntimeDigest, ap.PublicEntryRef, ap.DisplayName, ap.Binding.Key.Real.NodeID}
	leaks := func(text string) bool {
		for _, s := range secrets {
			if s != "" && strings.Contains(text, s) {
				return true
			}
		}
		return false
	}
	for _, v := range []any{pair, &pair, m, &m, []ProfilePair{pair}, map[string]PairMaterial{"k": m}, struct{ P ProfilePair }{pair}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			if leaks(fmt.Sprintf(verb, v)) {
				t.Fatal("formatted output exposes material")
			}
		}
		if leaks(fmt.Sprint(v)) || leaks(fmt.Sprintln(v)) {
			t.Fatal("printed output exposes material")
		}
	}
	for _, v := range []any{pair, &pair, m, &m, ap, struct {
		P ProfilePair
		M PairMaterial
	}{pair, m}} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal("marshal")
		}
		if _, isApproval := v.(PairApproval); isApproval {
			continue // approval itself carries no protected bytes; only pair and material are excluded
		}
		if leaks(string(raw)) {
			t.Fatal("json exposes material")
		}
	}
	for _, v := range []any{pair, m} {
		raw, _ := json.Marshal(v)
		if string(raw) != "{}" {
			t.Fatal("json fields not excluded")
		}
	}
	var zeroPair ProfilePair
	var zeroMaterial PairMaterial
	if pair.String() != zeroPair.String() || pair.GoString() != zeroPair.GoString() ||
		m.String() != zeroMaterial.String() || m.GoString() != zeroMaterial.GoString() || pair.String() == "" || m.String() == "" {
		t.Fatal("redaction not constant")
	}
}
