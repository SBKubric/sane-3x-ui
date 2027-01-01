package pgread_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// Unit tests for the owner checkpoint codec and source over the scripted
// synthetic driver. They use only the public API and never match SQL text:
// the WHERE-side current_setting and directory checks are proven against a
// real server by the PostgreSQL tests, here a missing row models them.

const (
	ckProfile = "823e4567-e89b-12d3-a456-426614174010"
	ckOp      = "923e4567-e89b-12d3-a456-426614174011"
)

var ckCols = []string{"sequence_no", "withdrawn", "evidence", "prior_withdrawal", "directory_current"}

func ckNow() time.Time { return upT0.Add(time.Minute) }

func ckScope() feed.Scope {
	return feed.Scope{SubscriptionID: upSub, ProfileID: ckProfile, ChainID: upChain, Protocol: "VLESS", Role: "DEFAULT"}
}

func ckFence() feed.Fence {
	return feed.Fence{NodeID: upNode, AssignmentID: upAsg, AssignmentGeneration: "1", AgentIncarnation: upInc,
		OperationID: ckOp, DesiredRevision: "1", DocumentRevision: "1", TopologyRevision: "1",
		ProfileGeneration: "1", EntitlementRevision: "7", RevocationRevision: "1"}
}

// ckView is a fresh independent owner view (online, as separately approved)
// and coverage. Every call returns unshared data.
func ckView() (handoff.OwnerView, pgusage.Coverage) {
	// stWorld: absolute expiry with an empty pending duration ("0" plus an
	// expiry is an invalid combination the writer-side encode refuses).
	w := stWorld()
	exp := upT0.Add(48 * time.Hour)
	rc := w.rc
	hexp := *rc.Header.ExpiresAt
	rc.Header.ExpiresAt = &hexp
	return handoff.OwnerView{
		Authority: feed.Authority{
			Caller:  &feed.Caller{Kind: "FEED_BEARER", AccountID: upAcct, SubscriptionID: upSub, BearerRevision: "3", CredentialCurrent: true},
			Receipt: &rc,
			Entitlement: feed.Entitlement{SubscriptionID: upSub, EntitlementRevision: "7", QuotaBytes: "1000",
				PendingDurationMs: "", Enabled: true, ExpiresAt: &exp},
			Context: feed.ReadContext{CurrentAuthorityWatermark: "5", WriterOnline: true},
			Profiles: map[string]feed.Profile{ckProfile: {Scope: ckScope(), Fence: ckFence(), ConfigRef: "cfg-1",
				Kind: "DIRECT", Access: "PUBLIC", Availability: "AVAILABLE"}},
			Bindings: map[string]feed.Binding{"cfg-1": {Scope: ckScope(), Fence: ckFence()}},
		},
		ObjectID: "obj-9",
	}, w.cov
}

func ckKey() delivery.ReadKey { return upBase().key.Scope }

func ckEncode(t *testing.T) []byte {
	t.Helper()
	v, c := ckView()
	raw, err := pgread.EncodeCheckpoint(v, c, 1)
	if err != nil || len(raw) == 0 {
		t.Fatalf("encode: %v, %d bytes", err, len(raw))
	}
	return raw
}

func ckRow(seq int64, raw []byte) []driver.Value {
	return []driver.Value{seq, false, raw, false, true}
}

func ckStep(rows ...[]driver.Value) upStep { return upStep{cols: ckCols, rows: rows} }

type ckRun struct {
	d       *upDB
	onlineN int
	view    handoff.OwnerView
	cov     pgusage.Coverage
	err     error
}

func ckRead(t *testing.T, ctx context.Context, key delivery.ReadKey, now time.Time, online func(int) bool, steps ...upStep) *ckRun {
	t.Helper()
	d, tx := upOpen(t, steps...)
	r := &ckRun{d: d}
	src := pgread.CheckpointOwner(func() time.Time { return now }, func(c context.Context) bool {
		if c == nil {
			t.Error("online policy got nil ctx")
		}
		r.onlineN++
		return online == nil || online(r.onlineN)
	})
	r.view, r.cov, r.err = src(ctx, tx, key)
	if d.commits != 0 || d.rollbacks != 0 {
		t.Error("source ended the caller's tx")
	}
	return r
}

func ckDenied(t *testing.T, name string, r *ckRun, maxQueries int) {
	t.Helper()
	if r.err != feed.ErrUntrustedSnapshot {
		t.Errorf("%s: err %v, want exactly ErrUntrustedSnapshot", name, r.err)
	}
	if !reflect.DeepEqual(r.view, handoff.OwnerView{}) || !reflect.DeepEqual(r.cov, pgusage.Coverage{}) {
		t.Errorf("%s: non-zero output on error", name)
	}
	if len(r.d.sqls) > maxQueries {
		t.Errorf("%s: %d queries, want at most %d (no fallback)", name, len(r.d.sqls), maxQueries)
	}
}

func TestCheckpointValidRoundTrip(t *testing.T) {
	raw := ckEncode(t)
	in, cin := ckView()
	want, wantCov := ckView()
	want.Authority.Caller = &feed.Caller{Kind: "FEED_BEARER", AccountID: upAcct, SubscriptionID: upSub, BearerRevision: "3", CredentialCurrent: true}
	want.Authority.Context = feed.ReadContext{Now: ckNow(), CurrentAuthorityWatermark: "5", WriterOnline: true}

	r := ckRead(t, context.Background(), ckKey(), ckNow(), nil, ckStep(ckRow(1, raw)))
	if r.err != nil {
		t.Fatalf("valid checkpoint refused: %v", r.err)
	}
	if !reflect.DeepEqual(r.view, want) || !reflect.DeepEqual(r.cov, wantCov) {
		t.Fatalf("round trip differs:\n got %+v\nwant %+v", r.view, want)
	}
	if len(r.d.sqls) != 1 {
		t.Errorf("%d queries, want one read-only query", len(r.d.sqls))
	}
	if r.onlineN < 2 {
		t.Errorf("online policy consulted %d times, want before and after the read", r.onlineN)
	}
	if r.view.Authority.Caller == in.Authority.Caller {
		t.Error("caller pointer copied from the encode input")
	}
	// Deterministic and non-mutating.
	raw2, err := pgread.EncodeCheckpoint(in, cin, 1)
	if err != nil || !bytes.Equal(raw, raw2) {
		t.Errorf("encode not deterministic: %v", err)
	}
	ref, refCov := ckView()
	if !reflect.DeepEqual(in, ref) || !reflect.DeepEqual(cin, refCov) {
		t.Error("EncodeCheckpoint mutated its inputs")
	}
}

func TestCheckpointPayloadHasNoTransientFields(t *testing.T) {
	v, c := ckView()
	v.Authority.Context.Now = time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	raw, err := pgread.EncodeCheckpoint(v, c, 1)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	low := strings.ToLower(string(raw))
	for _, bad := range []string{"caller", "writer", "online", "offline", "2031", "credential", "fragment", "bearer_value", "bearer_digest", "token_digest"} {
		if strings.Contains(low, bad) {
			t.Errorf("payload contains transient or secret-looking %q", bad)
		}
	}
	if len(raw) > 4<<20 || !json.Valid(raw) {
		t.Errorf("payload size %d or not JSON", len(raw))
	}
	// Transient input values never reach the output.
	r := ckRead(t, context.Background(), ckKey(), ckNow(), nil, ckStep(ckRow(1, raw)))
	if r.err != nil || !r.view.Authority.Context.Now.Equal(ckNow()) {
		t.Errorf("Now not the trusted clock: %v %v", r.err, r.view.Authority.Context.Now)
	}
}

func TestCheckpointEncodeRefusals(t *testing.T) {
	cases := map[string]func(*handoff.OwnerView, *pgusage.Coverage){
		"nil caller":       func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Caller = nil },
		"wrong kind":       func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Caller.Kind = "ADMIN" },
		"credential stale": func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Caller.CredentialCurrent = false },
		"caller account":   func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Caller.AccountID = upOther },
		"caller sub":       func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Caller.SubscriptionID = upOther },
		"caller revision":  func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Caller.BearerRevision = "4" },
		"writer offline":   func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Context.WriterOnline = false },
		"offline grant": func(v *handoff.OwnerView, _ *pgusage.Coverage) {
			v.Authority.Context.OfflineEntitlementConfirmed = true
		},
		"nil receipt":                func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Receipt = nil },
		"empty watermark":            func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Context.CurrentAuthorityWatermark = "" },
		"watermark differs":          func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Context.CurrentAuthorityWatermark = "6" },
		"blank object":               func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.ObjectID = " " },
		"receipt sub":                func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Receipt.SubscriptionID = upOther },
		"receipt pending+expiry":     func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Receipt.Header.PendingDurationMs = "1000" },
		"entitlement pending+expiry": func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Entitlement.PendingDurationMs = "1000" },
		"receipt revision":           func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Receipt.BearerRevision = "03" },
		"receipt window": func(v *handoff.OwnerView, _ *pgusage.Coverage) {
			v.Authority.Receipt.ValidUntil = v.Authority.Receipt.AsOf
		},
		"receipt zero time": func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Receipt.AsOf = time.Time{} },
		"entitlement sub":   func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Entitlement.SubscriptionID = upOther },
		"entitlement rev":   func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Entitlement.EntitlementRevision = "07" },
		"entitlement empty": func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Entitlement.EntitlementRevision = "" },
		"nil profiles":      func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Profiles = nil },
		"nil bindings":      func(v *handoff.OwnerView, _ *pgusage.Coverage) { v.Authority.Bindings = nil },
		"profile key": func(v *handoff.OwnerView, _ *pgusage.Coverage) {
			p := v.Authority.Profiles[ckProfile]
			v.Authority.Profiles = map[string]feed.Profile{upOther: p}
		},
		"foreign profile": func(v *handoff.OwnerView, _ *pgusage.Coverage) {
			p := v.Authority.Profiles[ckProfile]
			p.Scope.SubscriptionID = upOther
			v.Authority.Profiles[ckProfile] = p
		},
		"foreign binding": func(v *handoff.OwnerView, _ *pgusage.Coverage) {
			b := v.Authority.Bindings["cfg-1"]
			b.Scope.SubscriptionID = upOther
			v.Authority.Bindings["cfg-1"] = b
		},
		"coverage sub":       func(_ *handoff.OwnerView, c *pgusage.Coverage) { c.Subscription = upOther },
		"coverage no roster": func(_ *handoff.OwnerView, c *pgusage.Coverage) { c.Reporters = nil },
		"coverage dup roster": func(_ *handoff.OwnerView, c *pgusage.Coverage) {
			c.Reporters = []pgusage.Reporter{c.Reporters[0], c.Reporters[0]}
		},
		"coverage zero time": func(_ *handoff.OwnerView, c *pgusage.Coverage) { c.VerifiedAt = time.Time{} },
		"coverage unordered": func(_ *handoff.OwnerView, c *pgusage.Coverage) { c.VerifiedAt = c.ValidUntil },
		"coverage too short": func(_ *handoff.OwnerView, c *pgusage.Coverage) { c.ValidUntil = upT0.Add(5 * time.Minute) },
	}
	names := make([]string, 0, len(cases))
	for n := range cases {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		v, c := ckView()
		cases[n](&v, &c)
		raw, err := pgread.EncodeCheckpoint(v, c, 1)
		if err != feed.ErrUntrustedSnapshot || raw != nil {
			t.Errorf("%s: got %d bytes, %v; want nil and ErrUntrustedSnapshot", n, len(raw), err)
		}
	}
	for _, seq := range []int64{0, -1} {
		v, c := ckView()
		if raw, err := pgread.EncodeCheckpoint(v, c, seq); err != feed.ErrUntrustedSnapshot || raw != nil {
			t.Errorf("sequence %d accepted", seq)
		}
	}
	// A non-UTC zone must never round-trip lossy: refuse or stay equal.
	v, c := ckView()
	v.Authority.Receipt.AsOf = v.Authority.Receipt.AsOf.In(time.FixedZone("x", 3600))
	if raw, err := pgread.EncodeCheckpoint(v, c, 1); err == nil {
		r := ckRead(t, context.Background(), ckKey(), ckNow(), nil, ckStep(ckRow(1, raw)))
		if r.err == nil && !reflect.DeepEqual(*r.view.Authority.Receipt, *v.Authority.Receipt) {
			t.Error("lossy time round trip accepted")
		}
	}
}

func ckTopKeys(t *testing.T, raw []byte) ([]string, map[string]json.RawMessage) {
	t.Helper()
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		t.Fatalf("payload is not an object: %v", err)
	}
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks, m
}

func TestCheckpointRejectsNonCanonicalAndLossyBytes(t *testing.T) {
	raw := ckEncode(t)
	keys, m := ckTopKeys(t, raw)
	var scalarKey string
	for _, k := range keys {
		if v := m[k]; len(v) > 0 && v[0] != '{' && v[0] != '[' {
			scalarKey = k
			break
		}
	}
	if scalarKey == "" {
		t.Fatal("no scalar top-level field")
	}
	first := keys[0]
	bad := map[string][]byte{
		"nil":             nil,
		"empty":           {},
		"null":            []byte("null"),
		"empty object":    []byte("{}"),
		"array":           []byte("[]"),
		"truncated":       raw[:len(raw)-1],
		"trailing junk":   append(append([]byte{}, raw...), 'x'),
		"trailing space":  append(append([]byte{}, raw...), ' '),
		"trailing doc":    append(append([]byte{}, raw...), raw...),
		"leading space":   append([]byte{' '}, raw...),
		"indented":        func() []byte { var b bytes.Buffer; _ = json.Indent(&b, raw, "", " "); return b.Bytes() }(),
		"unknown field":   append(append([]byte{}, raw[:len(raw)-1]...), []byte(`,"zz_extra":1}`)...),
		"duplicate field": append([]byte(`{"`+scalarKey+`":`+string(m[scalarKey])+`,`), raw[1:]...),
		"alias case":      bytes.Replace(raw, []byte(`"`+first+`":`), []byte(`"`+strings.ToUpper(first)+`":`), 1),
		"escaped key":     bytes.Replace(raw, []byte(`"`+first+`":`), []byte(fmt.Sprintf(`"\u%04x%s":`, first[0], first[1:])), 1),
		"oversize":        append(append([]byte{}, raw[:len(raw)-1]...), []byte(`,"z":"`+strings.Repeat("a", 4<<20)+`"}`)...),
		"garbage":         []byte("not json"),
	}
	names := make([]string, 0, len(bad))
	for n := range bad {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := ckRead(t, context.Background(), ckKey(), ckNow(), nil, ckStep(ckRow(1, bad[n])))
		ckDenied(t, n, r, 1)
	}
	// Any single-byte corruption of the valid payload is either refused or, when
	// it is another well-formed receipt under the same key (the format is
	// canonical, not signed; StoredOwner checks it against stored evidence), it
	// must be exactly and losslessly what was supplied and stay bound to the key.
	for i := 0; i < len(raw); i += 17 {
		c := append([]byte{}, raw...)
		c[i] ^= 0x01
		pristine := append([]byte{}, c...)
		key := ckKey()
		r := ckRead(t, context.Background(), key, ckNow(), nil, ckStep(ckRow(1, c)))
		if !bytes.Equal(c, pristine) || key != ckKey() {
			t.Errorf("byte %d: inputs changed by the read", i)
		}
		if r.err != nil {
			ckDenied(t, fmt.Sprintf("byte %d", i), r, 1)
			continue
		}
		rc := r.view.Authority.Receipt
		cl := r.view.Authority.Caller
		if rc == nil || cl == nil {
			t.Errorf("byte %d: accepted without receipt or caller", i)
			continue
		}
		if rc.AccountID != key.AccountID || rc.SubscriptionID != key.SubscriptionID ||
			rc.BearerRevision != key.BearerRevision || rc.Representation != key.Representation ||
			cl.AccountID != key.AccountID || cl.SubscriptionID != key.SubscriptionID || cl.BearerRevision != key.BearerRevision ||
			r.cov.Subscription != key.SubscriptionID ||
			r.view.Authority.Context.CurrentAuthorityWatermark != rc.AuthorityWatermark {
			t.Errorf("byte %d: accepted view not bound to the key or watermark", i)
		}
		re, err := pgread.EncodeCheckpoint(r.view, r.cov, 1)
		if err != nil || !bytes.Equal(re, pristine) {
			t.Errorf("byte %d: accepted mutation does not re-encode to the exact supplied bytes (%v)", i, err)
		}
	}
}

// A receipt whose header differs by exactly one canonical number from the
// stored evidence is independent valid data: the checkpoint source may accept
// it, but StoredOwner's comparison with the stored proof must refuse before the
// ledger or any object is consulted.
func TestCheckpointDifferentHeaderNumberRefusedByStoredOwner(t *testing.T) {
	stored := func(v handoff.OwnerView) []driver.Value {
		rc := v.Authority.Receipt
		h := rc.Header
		ns := func(tm time.Time) string { return fmt.Sprint(tm.UnixNano()) }
		up, _ := strconv.ParseInt(h.Usage.UpBytes, 10, 64)
		down, _ := strconv.ParseInt(h.Usage.DownBytes, 10, 64)
		return []driver.Value{stRef, int64(11), rc.AuthorityWatermark, h.QuotaBytes, nil, ns(rc.AsOf), ns(rc.ValidUntil),
			ns(*h.ExpiresAt), up, down, h.Usage.ObservedAt.UnixNano(), upChain, upInc, upNode, upAsg, int64(3), int64(5)}
	}
	cols := []string{"ref", "epoch", "watermark", "quota", "pending", "as_of", "valid_until", "expires", "up", "down", "observed",
		"chain", "incarnation", "node", "assignment", "generation", "min_ack"}
	run := func(view handoff.OwnerView, cov pgusage.Coverage, evidence handoff.OwnerView) (*upDB, error) {
		raw, err := pgread.EncodeCheckpoint(view, cov, 1)
		if err != nil {
			t.Fatalf("independent mutated data must encode: %v", err)
		}
		d, tx := upOpen(t, ckStep(ckRow(1, raw)), upStep{cols: cols, rows: [][]driver.Value{stored(evidence)}})
		src := pgread.CheckpointOwner(ckNow, func(context.Context) bool { return true })
		_, err = pgread.StoredOwner(src, ckNow)(context.Background(), tx, ckKey())
		return d, err
	}

	// Control: identical stored evidence passes the comparison and only then
	// reaches the (unscripted, so failing) ledger query: three statements.
	v0, c0 := ckView()
	if d, err := run(v0, c0, v0); err != feed.ErrUntrustedSnapshot || len(d.sqls) != 3 {
		t.Fatalf("control: %d statements, %v; want the comparison to pass and stop at the ledger", len(d.sqls), err)
	}

	mutations := map[string]func(*feed.Header){
		"quota": func(h *feed.Header) { h.QuotaBytes = "1001" },
		"up":    func(h *feed.Header) { h.Usage.UpBytes = "11" },
		"down":  func(h *feed.Header) { h.Usage.DownBytes = "8" },
	}
	for name, mut := range mutations {
		v, c := ckView()
		mut(&v.Authority.Receipt.Header)
		ref, _ := ckView()
		d, err := run(v, c, ref)
		if err != feed.ErrUntrustedSnapshot {
			t.Errorf("%s: got %v, want ErrUntrustedSnapshot", name, err)
		}
		if len(d.sqls) != 2 {
			t.Errorf("%s: %d statements, want refusal right after the stored-evidence comparison", name, len(d.sqls))
		}
	}
}

func TestCheckpointScopeAndSequenceAreExact(t *testing.T) {
	raw := ckEncode(t)
	k := ckKey()
	for name, mut := range map[string]func(*delivery.ReadKey){
		"account":        func(k *delivery.ReadKey) { k.AccountID = upOther },
		"subscription":   func(k *delivery.ReadKey) { k.SubscriptionID = upOther },
		"bearer":         func(k *delivery.ReadKey) { k.BearerRevision = "4" },
		"representation": func(k *delivery.ReadKey) { k.Representation = "Plain" },
	} {
		key := k
		mut(&key)
		ckDenied(t, "foreign "+name, ckRead(t, context.Background(), key, ckNow(), nil, ckStep(ckRow(1, raw))), 1)
	}
	// Invalid requests are refused before any data is read.
	for name, mut := range map[string]func(*delivery.ReadKey){
		"empty":          func(k *delivery.ReadKey) { *k = delivery.ReadKey{} },
		"upper uuid":     func(k *delivery.ReadKey) { k.AccountID = strings.ToUpper(k.AccountID) },
		"leading zero":   func(k *delivery.ReadKey) { k.BearerRevision = "03" },
		"blank repr":     func(k *delivery.ReadKey) { k.Representation = " " },
		"account == sub": func(k *delivery.ReadKey) { k.AccountID = k.SubscriptionID },
	} {
		key := k
		mut(&key)
		ckDenied(t, "invalid "+name, ckRead(t, context.Background(), key, ckNow(), nil, ckStep(ckRow(1, raw))), 0)
	}
	// The stored sequence must be the sequence the evidence was written for.
	for _, seq := range []int64{0, 2, -1, 1 << 40} {
		ckDenied(t, "sequence mismatch", ckRead(t, context.Background(), k, ckNow(), nil, ckStep(ckRow(seq, raw))), 1)
	}
	v, c := ckView()
	raw2, err := pgread.EncodeCheckpoint(v, c, 2)
	if err != nil {
		t.Fatal(err)
	}
	if r := ckRead(t, context.Background(), k, ckNow(), nil, ckStep(ckRow(2, raw2))); r.err != nil {
		t.Errorf("sequence 2 evidence at sequence 2 refused: %v", r.err)
	}
	ckDenied(t, "seq 2 evidence at 1", ckRead(t, context.Background(), k, ckNow(), nil, ckStep(ckRow(1, raw2))), 1)
}

func TestCheckpointUsesTrustedClockWithExclusiveEnd(t *testing.T) {
	raw := ckEncode(t)
	w := upBase()
	ok := map[string]time.Time{
		"as of":           w.rc.AsOf,
		"mid":             ckNow(),
		"last nanosecond": w.rc.ValidUntil.Add(-1),
	}
	for n, now := range ok {
		if r := ckRead(t, context.Background(), ckKey(), now, nil, ckStep(ckRow(1, raw))); r.err != nil || !r.view.Authority.Context.Now.Equal(now) {
			t.Errorf("%s: %v", n, r.err)
		}
	}
	no := map[string]time.Time{
		"before as of":    w.rc.AsOf.Add(-1),
		"before coverage": w.cov.VerifiedAt.Add(-1),
		"at valid until":  w.rc.ValidUntil,
		"after valid":     w.rc.ValidUntil.Add(time.Hour),
		"zero":            {},
	}
	for n, now := range no {
		ckDenied(t, n, ckRead(t, context.Background(), ckKey(), now, nil, ckStep(ckRow(1, raw))), 1)
	}
	// A nil clock is refused.
	d, tx := upOpen(t, ckStep(ckRow(1, raw)))
	v, c, err := pgread.CheckpointOwner(nil, func(context.Context) bool { return true })(context.Background(), tx, ckKey())
	if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(v, handoff.OwnerView{}) || !reflect.DeepEqual(c, pgusage.Coverage{}) || len(d.sqls) != 0 {
		t.Errorf("nil clock: %v", err)
	}
}

func TestCheckpointWithdrawalIsFinalAndDirectoryIsRequired(t *testing.T) {
	raw := ckEncode(t)
	cases := map[string][]driver.Value{
		"withdrawn latest":            {int64(1), true, nil, true, true},
		"withdrawn with evidence":     {int64(1), true, raw, true, true},
		"withdrawn not prior":         {int64(1), true, raw, false, true},
		"later record after withdraw": {int64(3), false, raw, true, true},
		"directory not current":       {int64(1), false, raw, false, false},
		"directory and withdrawn":     {int64(1), true, nil, true, false},
		"nil evidence":                {int64(1), false, nil, false, true},
		"empty evidence":              {int64(1), false, []byte{}, false, true},
	}
	for n, row := range cases {
		ckDenied(t, n, ckRead(t, context.Background(), ckKey(), ckNow(), nil, ckStep(row)), 1)
	}
	// Canonical encoding is bound to the same sequence (not authentication), so
	// a later record that merely looks reapproved is still denied by the prior
	// withdrawal.
	v, c := ckView()
	raw3, _ := pgread.EncodeCheckpoint(v, c, 3)
	ckDenied(t, "reapproved-looking sequence 3", ckRead(t, context.Background(), ckKey(), ckNow(), nil, ckStep([]driver.Value{int64(3), false, raw3, true, true})), 1)
}

func TestCheckpointMalformedRowsNeverFallBack(t *testing.T) {
	raw := ckEncode(t)
	good := ckRow(1, raw)
	older := ckRow(1, raw)
	cases := map[string]upStep{
		"no rows":          ckStep(),
		"two rows":         ckStep(good, older),
		"query error":      {queryErr: context.DeadlineExceeded},
		"four columns":     {cols: ckCols[:4], rows: [][]driver.Value{good[:4]}},
		"six columns":      {cols: append(append([]string{}, ckCols...), "x"), rows: [][]driver.Value{append(append([]driver.Value{}, good...), true)}},
		"seq string":       ckStep([]driver.Value{"1", false, raw, false, true}),
		"seq bytes":        ckStep([]driver.Value{[]byte("1"), false, raw, false, true}),
		"seq float":        ckStep([]driver.Value{float64(1), false, raw, false, true}),
		"seq bool":         ckStep([]driver.Value{true, false, raw, false, true}),
		"seq null":         ckStep([]driver.Value{nil, false, raw, false, true}),
		"withdrawn int":    ckStep([]driver.Value{int64(1), int64(0), raw, false, true}),
		"withdrawn string": ckStep([]driver.Value{int64(1), "false", raw, false, true}),
		"withdrawn null":   ckStep([]driver.Value{int64(1), nil, raw, false, true}),
		"evidence string":  ckStep([]driver.Value{int64(1), false, string(raw), false, true}),
		"evidence int":     ckStep([]driver.Value{int64(1), false, int64(7), false, true}),
		"prior int":        ckStep([]driver.Value{int64(1), false, raw, int64(0), true}),
		"prior null":       ckStep([]driver.Value{int64(1), false, raw, nil, true}),
		"directory int":    ckStep([]driver.Value{int64(1), false, raw, false, int64(1)}),
		"directory string": ckStep([]driver.Value{int64(1), false, raw, false, "t"}),
		"directory null":   ckStep([]driver.Value{int64(1), false, raw, false, nil}),
		"garbage evidence": ckStep(ckRow(1, []byte("garbage"))),
		"prior true":       ckStep([]driver.Value{int64(1), false, raw, true, true}),
	}
	names := make([]string, 0, len(cases))
	for n := range cases {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		// A second valid row is scripted to prove it is never consulted.
		ckDenied(t, n, ckRead(t, context.Background(), ckKey(), ckNow(), nil, cases[n], ckStep(older)), 1)
	}
}

func TestCheckpointRequiresLiveOnlinePolicyAndContext(t *testing.T) {
	raw := ckEncode(t)
	step := ckStep(ckRow(1, raw))
	bg := context.Background()

	ckDenied(t, "offline before", ckRead(t, bg, ckKey(), ckNow(), func(int) bool { return false }, step), 0)
	ckDenied(t, "offline after read", ckRead(t, bg, ckKey(), ckNow(), func(n int) bool { return n < 2 }, step), 1)

	d, tx := upOpen(t, step)
	v, c, err := pgread.CheckpointOwner(ckNow, nil)(bg, tx, ckKey())
	if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(v, handoff.OwnerView{}) || !reflect.DeepEqual(c, pgusage.Coverage{}) || len(d.sqls) != 0 {
		t.Errorf("nil online policy: %v", err)
	}

	src := pgread.CheckpointOwner(ckNow, func(context.Context) bool { return true })
	if v, c, err = src(bg, nil, ckKey()); err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(v, handoff.OwnerView{}) || !reflect.DeepEqual(c, pgusage.Coverage{}) {
		t.Errorf("nil tx: %v", err)
	}
	d, tx = upOpen(t, step)
	if v, c, err = src(upNilCtx, tx, ckKey()); err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(v, handoff.OwnerView{}) || !reflect.DeepEqual(c, pgusage.Coverage{}) || len(d.sqls) != 0 {
		t.Errorf("nil ctx: %v", err)
	}

	canceled, cancel := context.WithCancel(bg)
	cancel()
	ckDenied(t, "canceled before", ckRead(t, canceled, ckKey(), ckNow(), nil, step), 0)

	// Cancellation while the row is being read, and while online is consulted.
	mid, cancelMid := context.WithCancel(bg)
	s := ckStep(ckRow(1, raw))
	s.onEOF = cancelMid
	ckDenied(t, "canceled during read", ckRead(t, mid, ckKey(), ckNow(), nil, s), 1)

	late, cancelLate := context.WithCancel(bg)
	ckDenied(t, "canceled at second online check", ckRead(t, late, ckKey(), ckNow(), func(n int) bool {
		if n == 2 {
			cancelLate()
		}
		return true
	}, step), 1)
}

// The source must never call back into the supplied clock or policy while
// holding a non-reentrant lock: a policy that re-enters the source on the same
// goroutine must complete, not deadlock.
func TestCheckpointCallbacksAreReentrant(t *testing.T) {
	raw := ckEncode(t)
	d, tx := upOpen(t, ckStep(ckRow(1, raw)), ckStep(ckRow(1, raw)))
	var src pgread.CurrentOwner
	depth := 0
	src = pgread.CheckpointOwner(func() time.Time { return ckNow() }, func(ctx context.Context) bool {
		if depth == 0 {
			depth++
			_, _, _ = src(ctx, tx, ckKey()) // result is irrelevant; it must return
		}
		return true
	})
	done := make(chan struct{})
	go func() { defer close(done); _, _, _ = src(context.Background(), tx, ckKey()) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("callback re-entry deadlocked")
	}
	_ = d
}
