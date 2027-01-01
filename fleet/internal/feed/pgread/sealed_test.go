package pgread_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
)

// Synthetic, test-only key material. Never a real credential.
func ocKey(seed byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i*7+1) ^ seed
	}
	return k
}

func ocCodec(t *testing.T, seed byte) *pgread.ObjectCodec {
	t.Helper()
	c, err := pgread.NewObjectCodec(ocKey(seed))
	if err != nil || c == nil {
		t.Fatalf("NewObjectCodec: %v", err)
	}
	return c
}

func ocSeal(t *testing.T, c *pgread.ObjectCodec, h *harness) []byte {
	t.Helper()
	b, err := c.Seal(h.view, h.prot)
	if err != nil || len(b) == 0 {
		t.Fatalf("Seal: %v", err)
	}
	return b
}

func ocPK(h *harness) handoff.PublicationKey {
	return handoff.PublicationKey{Scope: h.p.scope, Revision: h.p.rev, ObjectID: h.p.obj}
}

func ocRejectOpen(t *testing.T, name string, got pgread.Protected, err error) {
	t.Helper()
	if err != feed.ErrUntrustedSnapshot {
		t.Fatalf("%s: err = %v, want exactly feed.ErrUntrustedSnapshot", name, err)
	}
	if !reflect.DeepEqual(got, pgread.Protected{}) {
		t.Fatalf("%s: non-zero output with error", name)
	}
}

func TestObjectCodecConfigFailClosed(t *testing.T) {
	for name, k := range map[string][]byte{
		"nil": nil, "empty": {}, "short": make([]byte, 31), "long": bytes.Repeat([]byte{7}, 33), "zero": make([]byte, 32),
	} {
		c, err := pgread.NewObjectCodec(k)
		if err == nil || c != nil {
			t.Fatalf("%s key accepted", name)
		}
	}
	if _, err := pgread.NewObjectCodec(ocKey(0)); err != nil {
		t.Fatalf("valid key rejected: %v", err)
	}
}

func TestObjectCodecKeyCopiedAndRedacted(t *testing.T) {
	h := newHarness(t, defaultParams())
	key := ocKey(0)
	c, err := pgread.NewObjectCodec(key)
	if err != nil {
		t.Fatal(err)
	}
	sealed := ocSeal(t, c, h)
	for i := range key {
		key[i] = 0 // caller mutates its slice afterwards
	}
	if _, err := c.Open(ocPK(h), h.prot.Ref, sealed); err != nil {
		t.Fatalf("codec depended on caller's key slice: %v", err)
	}
	raw := ocKey(0)
	for _, s := range []string{
		fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), fmt.Sprintf("%s", c), fmt.Sprintf("%x", c),
		fmt.Sprintf("%v", *c), fmt.Sprintf("%+v", *c), fmt.Sprintf("%#v", *c), fmt.Sprintf("%d", *c),
	} {
		if strings.Contains(s, string(raw)) || strings.Contains(strings.ToLower(s), hex.EncodeToString(raw)) {
			t.Fatalf("formatted codec exposes key material")
		}
	}
}

func TestObjectCodecRoundTrip(t *testing.T) {
	h := newHarness(t, defaultParams())
	c := ocCodec(t, 0)
	sealed := ocSeal(t, c, h)
	got, err := c.Open(ocPK(h), h.prot.Ref, sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !reflect.DeepEqual(got, h.prot) {
		t.Fatalf("round trip differs")
	}
	// A separate codec with the same dedicated key opens it.
	if _, err := ocCodec(t, 0).Open(ocPK(h), h.prot.Ref, sealed); err != nil {
		t.Fatalf("second codec: %v", err)
	}
	// Ciphertext must not expose plaintext; sealing twice must differ (random nonce).
	for _, m := range []string{"vless://synthetic-A", h.p.ref, acct, "obj-1"} {
		if bytes.Contains(sealed, []byte(m)) {
			t.Fatalf("sealed bytes contain plaintext %q", m)
		}
	}
	if bytes.Equal(sealed, ocSeal(t, c, h)) {
		t.Fatal("two seals of the same object are identical")
	}
}

func TestObjectCodecRoundTripNilEmptyMissing(t *testing.T) {
	both := func(h *harness) []handoff.FragmentKey {
		return []handoff.FragmentKey{fragKey(ocPK(h), "A"), fragKey(ocPK(h), "B")}
	}
	cases := map[string]func(h *harness){
		"nil fragments":   func(h *harness) { h.prot.Fragments = nil; h.prot.Missing = both(h) },
		"empty fragments": func(h *harness) { h.prot.Fragments = []handoff.Fragment{}; h.prot.Missing = both(h) },
		"only missing B":  func(h *harness) {},
	}
	c := ocCodec(t, 0)
	for name, mut := range cases {
		h := newHarness(t, defaultParams())
		mut(h)
		sealed, err := c.Seal(h.view, h.prot)
		if err != nil {
			t.Fatalf("%s: Seal: %v", name, err)
		}
		got, err := c.Open(ocPK(h), h.prot.Ref, sealed)
		if err != nil {
			t.Fatalf("%s: Open: %v", name, err)
		}
		if !reflect.DeepEqual(got, h.prot) {
			t.Fatalf("%s: nil/empty or missing not preserved", name)
		}
		if (got.Fragments == nil) != (h.prot.Fragments == nil) || (got.Missing == nil) != (h.prot.Missing == nil) {
			t.Fatalf("%s: nil-ness changed", name)
		}
	}
	// Empty snapshot: nil vs empty lists, when the read set accepts it.
	for name, mk := range map[string]func() ([]handoff.Fragment, []handoff.FragmentKey){
		"nil lists": func() ([]handoff.Fragment, []handoff.FragmentKey) { return nil, nil },
		"empty lists": func() ([]handoff.Fragment, []handoff.FragmentKey) {
			return []handoff.Fragment{}, []handoff.FragmentKey{}
		},
	} {
		h := newHarness(t, defaultParams())
		h.prot.Publication.Snapshot.Entries = nil
		h.prot.Fragments, h.prot.Missing = mk()
		sealed, err := c.Seal(h.view, h.prot)
		if err != nil {
			if err != feed.ErrUntrustedSnapshot {
				t.Fatalf("%s: err = %v", name, err)
			}
			continue // not a valid read set; fail closed is correct
		}
		got, err := c.Open(ocPK(h), h.prot.Ref, sealed)
		if err != nil || !reflect.DeepEqual(got, h.prot) ||
			(got.Fragments == nil) != (h.prot.Fragments == nil) || (got.Missing == nil) != (h.prot.Missing == nil) {
			t.Fatalf("%s: not preserved: %v", name, err)
		}
	}
}

func TestObjectCodecSealRejects(t *testing.T) {
	c := ocCodec(t, 0)
	type tc struct {
		name string
		mut  func(h *harness)
	}
	for _, x := range []tc{
		{"ref not uuid", func(h *harness) { h.prot.Ref = "not-a-uuid" }},
		{"ref upper case", func(h *harness) { h.prot.Ref = strings.ToUpper(h.prot.Ref) }},
		{"empty ref", func(h *harness) { h.prot.Ref = "" }},
		{"publication scope differs", func(h *harness) { h.prot.Publication.Key.Scope.Representation = "other" }},
		{"publication revision differs", func(h *harness) { h.prot.Publication.Key.Revision = "13" }},
		{"publication object differs", func(h *harness) { h.prot.Publication.Key.ObjectID = "obj-2" }},
		{"owner object differs", func(h *harness) { h.view.ObjectID = "obj-2" }},
		{"owner receipt revision differs", func(h *harness) {
			r := *h.view.Authority.Receipt
			r.Revision = "13"
			h.view.Authority.Receipt = &r
		}},
		{"owner receipt account differs", func(h *harness) {
			r := *h.view.Authority.Receipt
			r.AccountID = otherUUID
			h.view.Authority.Receipt = &r
		}},
		{"owner receipt missing", func(h *harness) { h.view.Authority.Receipt = nil }},
		{"noncanonical revision", func(h *harness) {
			h.prot.Publication.Key.Revision = "012"
			r := *h.view.Authority.Receipt
			r.Revision = "012"
			h.view.Authority.Receipt = &r
		}},
		{"blank object id", func(h *harness) { h.prot.Publication.Key.ObjectID = " "; h.view.ObjectID = " " }},
		{"invalid utf-8 representation", func(h *harness) {
			bad := "vl\xffess"
			h.prot.Publication.Key.Scope.Representation = bad
			r := *h.view.Authority.Receipt
			r.Representation = bad
			h.view.Authority.Receipt = &r
		}},
		{"fragment for other publication", func(h *harness) {
			o := handoff.PublicationKey{Scope: h.p.scope, Revision: "99", ObjectID: h.p.obj}
			h.prot.Fragments = []handoff.Fragment{{Key: fragKey(o, "A"), ClientEntry: "x"}}
		}},
	} {
		h := newHarness(t, defaultParams())
		x.mut(h)
		out, err := c.Seal(h.view, h.prot)
		if err != feed.ErrUntrustedSnapshot || out != nil {
			t.Fatalf("%s: Seal = (%d bytes, %v), want nil and exact sentinel", x.name, len(out), err)
		}
	}
	if out, err := (*pgread.ObjectCodec)(nil).Seal(handoff.OwnerView{}, pgread.Protected{}); err == nil || out != nil {
		t.Fatal("nil codec sealed")
	}
}

func TestObjectCodecSealDoesNotMutateOrAlias(t *testing.T) {
	h := newHarness(t, defaultParams())
	c := ocCodec(t, 0)
	want := newHarness(t, defaultParams())
	sealed := ocSeal(t, c, h)
	if !reflect.DeepEqual(h.prot, want.prot) || !reflect.DeepEqual(h.view, want.view) {
		t.Fatal("Seal mutated its inputs")
	}
	// Later caller mutation does not change what was sealed.
	h.prot.Fragments[0].ClientEntry = "mutated"
	h.prot.Missing[0].RuntimeDigest = "mutated"
	got, err := c.Open(ocPK(want), want.prot.Ref, sealed)
	if err != nil || !reflect.DeepEqual(got, want.prot) {
		t.Fatalf("sealed value changed with caller mutation: %v", err)
	}
	// Mutating an opened result does not affect another open.
	got.Fragments[0].ClientEntry = "mutated"
	again, err := c.Open(ocPK(want), want.prot.Ref, sealed)
	if err != nil || !reflect.DeepEqual(again, want.prot) {
		t.Fatal("opened results share memory")
	}
}

func TestObjectCodecOpenRejects(t *testing.T) {
	h := newHarness(t, defaultParams())
	c := ocCodec(t, 0)
	sealed := ocSeal(t, c, h)
	pk := ocPK(h)
	ref := h.prot.Ref

	try := func(name string, c *pgread.ObjectCodec, k handoff.PublicationKey, r string, b []byte) {
		t.Helper()
		got, err := c.Open(k, r, b)
		ocRejectOpen(t, name, got, err)
	}
	with := func(f func(k *handoff.PublicationKey)) handoff.PublicationKey { k := pk; f(&k); return k }

	try("nil", c, pk, ref, nil)
	try("empty", c, pk, ref, []byte{})
	try("short", c, pk, ref, sealed[:5])
	try("truncated", c, pk, ref, sealed[:len(sealed)-1])
	try("appended", c, pk, ref, append(append([]byte(nil), sealed...), 0))
	try("oversized", c, pk, ref, make([]byte, 5<<20))
	try("wrong key", ocCodec(t, 1), pk, ref, sealed)
	try("nil codec", nil, pk, ref, sealed)
	try("other ref", c, pk, otherRef, sealed)
	try("empty ref", c, pk, "", sealed)
	try("account", c, with(func(k *handoff.PublicationKey) { k.Scope.AccountID = otherUUID }), ref, sealed)
	try("subscription", c, with(func(k *handoff.PublicationKey) { k.Scope.SubscriptionID = otherUUID }), ref, sealed)
	try("bearer revision", c, with(func(k *handoff.PublicationKey) { k.Scope.BearerRevision = "8" }), ref, sealed)
	try("representation", c, with(func(k *handoff.PublicationKey) { k.Scope.Representation = "other" }), ref, sealed)
	try("revision", c, with(func(k *handoff.PublicationKey) { k.Revision = "13" }), ref, sealed)
	try("object id", c, with(func(k *handoff.PublicationKey) { k.ObjectID = "obj-2" }), ref, sealed)
	try("invalid scope", c, with(func(k *handoff.PublicationKey) { k.Scope.AccountID = "x" }), ref, sealed)
	try("zero key", c, handoff.PublicationKey{}, ref, sealed)
	try("noncanonical revision", c, with(func(k *handoff.PublicationKey) { k.Revision = "012" }), ref, sealed)

	// Any single-bit change is detected.
	for i := 0; i < len(sealed); i++ {
		m := append([]byte(nil), sealed...)
		m[i] ^= 1
		try(fmt.Sprintf("flip byte %d", i), c, pk, ref, m)
	}
	// The untouched original still opens.
	if _, err := c.Open(pk, ref, sealed); err != nil {
		t.Fatalf("original no longer opens: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Reader
// ---------------------------------------------------------------------------

type ocSrc struct {
	calls int
	tx    *sql.Tx
	pk    handoff.PublicationKey
	ref   string
	out   []byte
	err   error
	hook  func()
}

func (s *ocSrc) fn(_ context.Context, tx *sql.Tx, pk handoff.PublicationKey, ref string) ([]byte, error) {
	s.calls++
	s.tx, s.pk, s.ref = tx, pk, ref
	if s.hook != nil {
		s.hook()
	}
	return s.out, s.err
}

func TestObjectCodecReaderSuccess(t *testing.T) {
	h := newHarness(t, defaultParams())
	c := ocCodec(t, 0)
	src := &ocSrc{out: ocSeal(t, c, h)}
	load := pgread.New(h.db, h.owner, c.Reader(src.fn))
	rec, err := load(context.Background(), h.p.scope)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if src.calls != 1 || src.tx == nil || src.pk != ocPK(h) || src.ref != h.p.ref {
		t.Fatalf("source call = %d pk=%+v ref=%q", src.calls, src.pk, src.ref)
	}
	if !reflect.DeepEqual(rec.Publication, h.prot.Publication) ||
		!reflect.DeepEqual(rec.Fragments, h.prot.Fragments) || !reflect.DeepEqual(rec.Missing, h.prot.Missing) {
		t.Fatal("records differ from sealed object")
	}
	// Exactly one tx, the lookup query, one commit and no other statement.
	want := []string{"begin", "owner", "query", "rows-close", "commit"}
	if got := h.f.events(); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestObjectCodecReaderFailures(t *testing.T) {
	c := ocCodec(t, 0)
	base := newHarness(t, defaultParams())
	good := ocSeal(t, c, base)

	// Sealed object for a different reference/revision must not be accepted.
	p2 := defaultParams()
	p2.ref = otherRef
	h2 := newHarness(t, p2)
	otherSealed := ocSeal(t, c, h2)

	p3 := defaultParams()
	p3.rev = "13"
	h3 := newHarness(t, p3)
	otherRev := ocSeal(t, c, h3)

	garbage := append([]byte(nil), good...)
	garbage[len(garbage)/2] ^= 0x80

	for name, s := range map[string]*ocSrc{
		"source error":   {err: errors.New("db down")},
		"source nothing": {},
		"garbage":        {out: garbage},
		"other ref":      {out: otherSealed},
		"other revision": {out: otherRev},
		"error + data":   {out: good, err: errors.New("x")},
	} {
		h := newHarness(t, defaultParams())
		rec, err := pgread.New(h.db, h.owner, c.Reader(s.fn))(context.Background(), h.p.scope)
		h.mustReject(rec, err)
		if s.calls != 1 {
			t.Fatalf("%s: source called %d times", name, s.calls)
		}
		if h.f.count("query") != 1 {
			t.Fatalf("%s: unexpected extra queries", name)
		}
	}

	// Wrong key codec in Reader.
	h := newHarness(t, defaultParams())
	s := &ocSrc{out: good}
	rec, err := pgread.New(h.db, h.owner, ocCodec(t, 1).Reader(s.fn))(context.Background(), h.p.scope)
	h.mustReject(rec, err)

	// Nil source and nil codec fail closed.
	h = newHarness(t, defaultParams())
	rec, err = pgread.New(h.db, h.owner, c.Reader(nil))(context.Background(), h.p.scope)
	h.mustReject(rec, err)
	h = newHarness(t, defaultParams())
	s = &ocSrc{out: good}
	rec, err = pgread.New(h.db, h.owner, (*pgread.ObjectCodec)(nil).Reader(s.fn))(context.Background(), h.p.scope)
	h.mustReject(rec, err)
	if s.calls != 0 {
		t.Fatal("source called for nil codec")
	}
}

func TestObjectCodecReaderInvalidScopeNoCallback(t *testing.T) {
	c := ocCodec(t, 0)
	h := newHarness(t, defaultParams())
	s := &ocSrc{out: ocSeal(t, c, h)}
	bad := h.p.scope
	bad.AccountID = "nope"
	rec, err := pgread.New(h.db, h.owner, c.Reader(s.fn))(context.Background(), bad)
	if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(rec, handoff.Records{}) {
		t.Fatalf("got (%v)", err)
	}
	h.mustNotBegin()
	if s.calls != 0 {
		t.Fatal("source called for invalid scope")
	}

	// Direct use of the ObjectReader: invalid scope, nil tx, cancelled context.
	rd := c.Reader(s.fn)
	ctx := context.Background()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	pk := ocPK(h)
	badPK := pk
	badPK.Scope.SubscriptionID = "x"
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	for name, call := range map[string]func() (pgread.Protected, error){
		"nil tx":        func() (pgread.Protected, error) { return rd(ctx, nil, pk, h.p.ref) },
		"invalid scope": func() (pgread.Protected, error) { return rd(ctx, tx, badPK, h.p.ref) },
		"invalid ref":   func() (pgread.Protected, error) { return rd(ctx, tx, pk, "x") },
		"cancelled":     func() (pgread.Protected, error) { return rd(cctx, tx, pk, h.p.ref) },
		"nil context":   func() (pgread.Protected, error) { return rd(nil, tx, pk, h.p.ref) }, //nolint:staticcheck
	} {
		got, err := call()
		ocRejectOpen(t, name, got, err)
	}
	if s.calls != 0 {
		t.Fatalf("source called %d times on invalid input", s.calls)
	}
	if h.f.count("commit") != 0 || h.f.count("rollback") != 0 || h.f.count("query") != 0 {
		t.Fatalf("reader touched the transaction: %v", h.f.events())
	}

	// A valid direct call succeeds, still never commits or rolls back.
	s.out = ocSeal(t, c, h)
	got, err := rd(ctx, tx, pk, h.p.ref)
	if err != nil || !reflect.DeepEqual(got, h.prot) || s.calls != 1 || s.tx != tx {
		t.Fatalf("direct read: %v calls=%d", err, s.calls)
	}
	if h.f.count("commit") != 0 || h.f.count("rollback") != 0 {
		t.Fatal("reader ended the caller's transaction")
	}
}

func TestObjectCodecReaderCancellation(t *testing.T) {
	c := ocCodec(t, 0)
	h0 := newHarness(t, defaultParams())
	good := ocSeal(t, c, h0)

	// Cancelled during the source call: valid bytes must still be rejected.
	h := newHarness(t, defaultParams())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &ocSrc{out: good, hook: cancel}
	rec, err := pgread.New(h.db, h.owner, c.Reader(s.fn))(ctx, h.p.scope)
	h.mustReject(rec, err)
	if s.calls != 1 {
		t.Fatalf("source calls = %d", s.calls)
	}

	// Cancelled before the object stage (during owner): source is never called.
	h = newHarness(t, defaultParams())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	h.ownerHook = cancel2
	s = &ocSrc{out: good}
	rec, err = pgread.New(h.db, h.owner, c.Reader(s.fn))(ctx2, h.p.scope)
	h.mustReject(rec, err)
	if s.calls != 0 {
		t.Fatal("source called after cancellation")
	}
}

// Failures must never disclose ciphertext, key or coordinates in error text.
func TestObjectCodecErrorsDisclosNothing(t *testing.T) {
	h := newHarness(t, defaultParams())
	c := ocCodec(t, 0)
	sealed := ocSeal(t, c, h)
	bad := append([]byte(nil), sealed...)
	bad[0] ^= 1
	_, err := c.Open(ocPK(h), h.prot.Ref, bad)
	if err == nil {
		t.Fatal("tampered data opened")
	}
	msg := err.Error()
	for _, s := range []string{hex.EncodeToString(sealed), string(ocKey(0)), hex.EncodeToString(ocKey(0)), h.p.ref, acct, leakMarker} {
		if strings.Contains(msg, s) {
			t.Fatal("error discloses protected value")
		}
	}
	var _ = delivery.ReadKey{}
}
