package bearer_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/bearer"
)

// All values are synthetic; tests never print them.
const (
	acctID  = "a1111111-1111-4111-8111-111111111111"
	subID   = "22222222-2222-4222-9222-222222222222"
	segment = "synthetic-seg-1"
	probeID = "synthetic-probe-1"
)

func testKey() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i + 1)
	}
	return k
}

// expected is an independent stdlib computation of the documented derivation.
func expected(key []byte, seg string) bearer.Digest {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("fleet/feed/subid/v1"))
	m.Write([]byte{0})
	m.Write([]byte(seg))
	var d bearer.Digest
	copy(d[:], m.Sum(nil))
	return d
}

func goodRecord(seg string) bearer.Record {
	return bearer.Record{Digest: expected(testKey(), seg), AccountID: acctID,
		SubscriptionID: subID, BearerRevision: "7", Current: true}
}

func request(ctx context.Context, seg string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/sub/x", nil).WithContext(ctx)
	r.SetPathValue("subid", seg)
	return r
}

func newAuth(t *testing.T, probe string, l bearer.Lookup) *bearer.Authenticator {
	t.Helper()
	a, err := bearer.New(testKey(), probe, l)
	if err != nil || a == nil {
		t.Fatal("New failed for valid input")
	}
	return a
}

func fixed(rec bearer.Record, found bool, err error) bearer.Lookup {
	return func(context.Context, bearer.Digest) (bearer.Record, bool, error) { return rec, found, err }
}

func wantFail(t *testing.T, name string, c feed.Caller, err, sentinel error) {
	t.Helper()
	if err != sentinel { // exact sentinel, never wrapped
		t.Errorf("%s: error is not the exact expected sentinel", name)
	}
	if c != (feed.Caller{}) {
		t.Errorf("%s: caller is not zero on failure", name)
	}
}

func TestBearerDeriveMatchesIndependentHMAC(t *testing.T) {
	key := testKey()
	for _, seg := range []string{segment, "a", "A", "a b", "é", "@robotx", "x@robot", " lead", "trail ", "a\u00a0b", "..x", "a.b"} {
		got, err := bearer.Derive(key, seg)
		if err != nil {
			t.Fatal("valid segment rejected")
		}
		if got != expected(key, seg) {
			t.Error("derivation differs from independent HMAC")
		}
	}
	a, _ := bearer.Derive(key, "abc")
	b, _ := bearer.Derive(key, "ABC")
	if a == b {
		t.Error("normal IDs must not be case-folded")
	}
	k2 := testKey()
	k2[0] ^= 0xff
	c, _ := bearer.Derive(k2, "abc")
	if a == c {
		t.Error("different key gave same digest")
	}
}

func TestBearerDeriveRejectsBadKeyAndSegment(t *testing.T) {
	for name, k := range map[string][]byte{
		"nil": nil, "short": make([]byte, 31), "long": append(testKey(), 1), "zero": make([]byte, 32),
	} {
		if d, err := bearer.Derive(k, "abc"); err != feed.ErrUntrustedSnapshot || d != (bearer.Digest{}) {
			t.Errorf("key %s: want untrusted and zero digest", name)
		}
	}
	bad := []string{"", ".", "..", "a/b", "/", `a\b`, "\x00", "a\x01b", "a\x1fb", "a\x7f", "a\tb", "a\nb", "a\rb",
		"@robot", "@ROBOT", "@Robot", "@monitoring", "@MoNiToRiNg"}
	for _, s := range bad {
		if d, err := bearer.Derive(testKey(), s); err != feed.ErrUnauthenticated || d != (bearer.Digest{}) {
			t.Error("invalid segment class must be rejected as unauthenticated")
		}
	}
}

func TestBearerNewValidation(t *testing.T) {
	ok := fixed(bearer.Record{}, false, nil)
	for name, k := range map[string][]byte{"nil": nil, "short": make([]byte, 5), "zero": make([]byte, 32)} {
		if a, err := bearer.New(k, "", ok); a != nil || err != feed.ErrUntrustedSnapshot {
			t.Errorf("key %s: want nil and untrusted", name)
		}
	}
	if a, err := bearer.New(testKey(), "", nil); a != nil || err != feed.ErrUntrustedSnapshot {
		t.Error("nil lookup must be rejected")
	}
	for _, p := range []string{".", "..", "a/b", `a\b`, "a\x00", "@robot", "@Monitoring"} {
		if a, err := bearer.New(testKey(), p, ok); a != nil || err != feed.ErrUntrustedSnapshot {
			t.Error("unrepresentable probe must be rejected at construction")
		}
	}
	if a, err := bearer.New(testKey(), probeID, ok); a == nil || err != nil {
		t.Error("valid probe rejected")
	}
}

func TestBearerAuthenticateSuccess(t *testing.T) {
	var got bearer.Digest
	var calls int
	ctxKey := struct{}{}
	a := newAuth(t, "", func(ctx context.Context, d bearer.Digest) (bearer.Record, bool, error) {
		calls++
		got = d
		if ctx.Value(ctxKey) != "v" {
			t.Error("request context not passed to lookup")
		}
		return goodRecord(segment), true, nil
	})
	ctx := context.WithValue(context.Background(), ctxKey, "v")
	c, err := a.Authenticate(request(ctx, segment))
	if err != nil {
		t.Fatal("unexpected failure")
	}
	want := feed.Caller{Kind: "FEED_BEARER", AccountID: acctID, SubscriptionID: subID,
		BearerRevision: "7", CredentialCurrent: true}
	if c != want {
		t.Error("caller differs from exact expected value")
	}
	if calls != 1 || got != expected(testKey(), segment) {
		t.Error("lookup must be called once with exact digest")
	}
}

func TestBearerRevisionAcceptedForms(t *testing.T) {
	for _, rev := range []string{"0", "1", "10", "123456789012345678901234567890123456789"} {
		r := goodRecord(segment)
		r.BearerRevision = rev
		c, err := newAuth(t, "", fixed(r, true, nil)).Authenticate(request(context.Background(), segment))
		if err != nil || c.BearerRevision != rev {
			t.Error("canonical revision rejected or altered")
		}
	}
}

func TestBearerCopiesKey(t *testing.T) {
	key := testKey()
	var got bearer.Digest
	a, err := bearer.New(key, "", func(_ context.Context, d bearer.Digest) (bearer.Record, bool, error) {
		got = d
		return bearer.Record{}, false, nil
	})
	if err != nil {
		t.Fatal("New failed")
	}
	for i := range key {
		key[i] = 0
	}
	_, _ = a.Authenticate(request(context.Background(), segment))
	if got != expected(testKey(), segment) {
		t.Error("authenticator must snapshot the key")
	}
}

func TestBearerPathSemantics(t *testing.T) {
	var seen []bearer.Digest
	a := newAuth(t, "", func(_ context.Context, d bearer.Digest) (bearer.Record, bool, error) {
		seen = append(seen, d)
		return bearer.Record{}, false, nil
	})
	// No path value at all; query/header/cookie must not substitute.
	r := httptest.NewRequest(http.MethodGet, "/sub/"+segment+"?subid="+segment, nil)
	r.Header.Set("Authorization", "Bearer "+segment)
	r.Header.Set("X-Subid", segment)
	r.AddCookie(&http.Cookie{Name: "subid", Value: segment})
	c, err := a.Authenticate(r)
	wantFail(t, "missing", c, err, feed.ErrUnauthenticated)
	if len(seen) != 0 {
		t.Error("lookup called without a path segment")
	}
	// Exact segment, no trimming / folding / truncation.
	for _, s := range []string{"abc", "ABC", " abc", "abc ", "abc\u200b", "abcd"} {
		_, err := a.Authenticate(request(context.Background(), s))
		if err != feed.ErrUnauthenticated {
			t.Error("clean miss must be unauthenticated")
		}
	}
	if len(seen) != 6 {
		t.Fatal("each distinct segment must reach lookup")
	}
	for i := range seen {
		for j := i + 1; j < len(seen); j++ {
			if seen[i] == seen[j] {
				t.Error("distinct segments collapsed to one digest")
			}
		}
	}
	// Invalid decoded segments never reach lookup.
	n := len(seen)
	for _, s := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a\x7f", "@robot", "@MONITORING"} {
		c, err := a.Authenticate(request(context.Background(), s))
		wantFail(t, "invalid", c, err, feed.ErrUnauthenticated)
	}
	if len(seen) != n {
		t.Error("invalid segment reached lookup")
	}
}

func TestBearerRealMuxDecodesOnceByRouter(t *testing.T) {
	var seen []bearer.Digest
	a := newAuth(t, "", func(_ context.Context, d bearer.Digest) (bearer.Record, bool, error) {
		seen = append(seen, d)
		return bearer.Record{}, false, nil
	})
	var errs []error
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sub/{subid}", func(w http.ResponseWriter, r *http.Request) {
		_, err := a.Authenticate(r)
		errs = append(errs, err)
	})
	for _, p := range []string{"/sub/" + segment, "/sub/a%20b", "/sub/a%2Fb", "/sub/a%5Cb", "/sub/a%00b", "/sub/%40robot"} {
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	if len(errs) != 6 {
		t.Fatal("router did not dispatch all requests")
	}
	for _, e := range errs {
		if e != feed.ErrUnauthenticated {
			t.Error("miss/invalid must be unauthenticated")
		}
	}
	if len(seen) != 2 || seen[0] != expected(testKey(), segment) || seen[1] != expected(testKey(), "a b") {
		t.Error("only decoded valid segments must reach lookup, exactly once decoded")
	}
}

func TestBearerProbeExcludedBeforeLookup(t *testing.T) {
	var calls int
	a := newAuth(t, probeID, func(context.Context, bearer.Digest) (bearer.Record, bool, error) {
		calls++
		return goodRecord(probeID), true, nil // even a hostile backend must not authenticate it
	})
	c, err := a.Authenticate(request(context.Background(), probeID))
	wantFail(t, "probe", c, err, feed.ErrUnauthenticated)
	if calls != 0 {
		t.Error("probe must be refused before lookup")
	}
	// Exact match only: different case / neighbours are ordinary segments.
	for _, s := range []string{strings.ToUpper(probeID), probeID + "x", probeID[:len(probeID)-1]} {
		_, _ = a.Authenticate(request(context.Background(), s))
	}
	if calls != 3 {
		t.Error("non-probe segments must reach lookup")
	}
	// No probe configured: empty probe means none.
	var n int
	b := newAuth(t, "", func(context.Context, bearer.Digest) (bearer.Record, bool, error) {
		n++
		return bearer.Record{}, false, nil
	})
	_, _ = b.Authenticate(request(context.Background(), probeID))
	if n != 1 {
		t.Error("no probe configured yet segment excluded")
	}
}

func TestBearerCleanMissVsMalformed(t *testing.T) {
	ctx := context.Background()
	// Clean miss.
	c, err := newAuth(t, "", fixed(bearer.Record{}, false, nil)).Authenticate(request(ctx, segment))
	wantFail(t, "miss", c, err, feed.ErrUnauthenticated)

	// Conflicting data on not-found.
	for name, rec := range map[string]bearer.Record{
		"digest":  {Digest: expected(testKey(), segment)},
		"account": {AccountID: acctID},
		"sub":     {SubscriptionID: subID},
		"rev":     {BearerRevision: "1"},
		"current": {Current: true},
		"full":    goodRecord(segment),
	} {
		c, err := newAuth(t, "", fixed(rec, false, nil)).Authenticate(request(ctx, segment))
		wantFail(t, "notfound-"+name, c, err, feed.ErrUntrustedSnapshot)
	}

	mut := func(f func(*bearer.Record)) bearer.Record {
		r := goodRecord(segment)
		f(&r)
		return r
	}
	if strings.ToUpper(acctID) == acctID {
		t.Fatal("sanity: uppercase variant of acctID must differ from acctID")
	}
	malformed := map[string]bearer.Record{
		"zero digest":      mut(func(r *bearer.Record) { r.Digest = bearer.Digest{} }),
		"other digest":     goodRecord("another-segment"),
		"empty account":    mut(func(r *bearer.Record) { r.AccountID = "" }),
		"empty sub":        mut(func(r *bearer.Record) { r.SubscriptionID = "" }),
		"non uuid":         mut(func(r *bearer.Record) { r.AccountID = "not-a-uuid" }),
		"upper uuid":       mut(func(r *bearer.Record) { r.AccountID = strings.ToUpper(acctID) }),
		"braced uuid":      mut(func(r *bearer.Record) { r.AccountID = "{" + acctID + "}" }),
		"no dashes":        mut(func(r *bearer.Record) { r.SubscriptionID = strings.ReplaceAll(subID, "-", "") }),
		"version 0":        mut(func(r *bearer.Record) { r.AccountID = "11111111-1111-0111-8111-111111111111" }),
		"version 9":        mut(func(r *bearer.Record) { r.AccountID = "11111111-1111-9111-8111-111111111111" }),
		"bad variant":      mut(func(r *bearer.Record) { r.SubscriptionID = "22222222-2222-4222-c222-222222222222" }),
		"same ids":         mut(func(r *bearer.Record) { r.SubscriptionID = acctID }),
		"empty rev":        mut(func(r *bearer.Record) { r.BearerRevision = "" }),
		"leading zero":     mut(func(r *bearer.Record) { r.BearerRevision = "01" }),
		"double zero":      mut(func(r *bearer.Record) { r.BearerRevision = "00" }),
		"negative":         mut(func(r *bearer.Record) { r.BearerRevision = "-1" }),
		"plus":             mut(func(r *bearer.Record) { r.BearerRevision = "+1" }),
		"alpha":            mut(func(r *bearer.Record) { r.BearerRevision = "1a" }),
		"space":            mut(func(r *bearer.Record) { r.BearerRevision = " 1" }),
		"unicode digit":    mut(func(r *bearer.Record) { r.BearerRevision = "١" }),
		"trailing newline": mut(func(r *bearer.Record) { r.BearerRevision = "1\n" }),
	}
	for name, rec := range malformed {
		for _, cur := range []bool{true, false} { // echo validated even when not current
			rec.Current = cur
			c, err := newAuth(t, "", fixed(rec, true, nil)).Authenticate(request(ctx, segment))
			wantFail(t, "malformed-"+name, c, err, feed.ErrUntrustedSnapshot)
		}
	}
}

func TestBearerNotCurrentIsUnauthenticated(t *testing.T) {
	rec := goodRecord(segment)
	rec.Current = false
	c, err := newAuth(t, "", fixed(rec, true, nil)).Authenticate(request(context.Background(), segment))
	wantFail(t, "not current", c, err, feed.ErrUnauthenticated)
}

func TestBearerLookupErrorsNeverPropagate(t *testing.T) {
	for name, le := range map[string]error{
		"plain":           errors.New("backend down"),
		"wrapped plain":   fmt.Errorf("ctx: %w", errors.New("x")),
		"unauthenticated": feed.ErrUnauthenticated,
		"wrapped unauth":  fmt.Errorf("w: %w", feed.ErrUnauthenticated),
		"untrusted":       feed.ErrUntrustedSnapshot,
		"canceled":        context.Canceled,
	} {
		// Even with a fully valid record alongside the error.
		for _, rec := range []bearer.Record{{}, goodRecord(segment)} {
			for _, found := range []bool{false, true} {
				c, err := newAuth(t, "", fixed(rec, found, le)).Authenticate(request(context.Background(), segment))
				wantFail(t, "err-"+name, c, err, feed.ErrUntrustedSnapshot)
			}
		}
	}
}

func TestBearerNilZeroAndNilRequest(t *testing.T) {
	r := request(context.Background(), segment)
	var np *bearer.Authenticator
	c, err := np.Authenticate(r)
	wantFail(t, "nil auth", c, err, feed.ErrUntrustedSnapshot)
	var z bearer.Authenticator
	c, err = z.Authenticate(r)
	wantFail(t, "zero auth", c, err, feed.ErrUntrustedSnapshot)
	var calls int
	a := newAuth(t, "", func(context.Context, bearer.Digest) (bearer.Record, bool, error) {
		calls++
		return goodRecord(segment), true, nil
	})
	c, err = a.Authenticate(nil)
	wantFail(t, "nil request", c, err, feed.ErrUntrustedSnapshot)
	if calls != 0 {
		t.Error("nil request reached lookup")
	}
}

func TestBearerCancellation(t *testing.T) {
	var calls int
	a := newAuth(t, "", func(context.Context, bearer.Digest) (bearer.Record, bool, error) {
		calls++
		return goodRecord(segment), true, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Cancelled first, even for an invalid segment: context is checked before segment.
	for _, s := range []string{segment, "a/b", ""} {
		c, err := a.Authenticate(request(ctx, s))
		wantFail(t, "cancelled before", c, err, feed.ErrUntrustedSnapshot)
	}
	if calls != 0 {
		t.Error("cancelled request reached lookup")
	}

	// Cancelled during lookup: result must be discarded.
	ctx2, cancel2 := context.WithCancel(context.Background())
	b := newAuth(t, "", func(context.Context, bearer.Digest) (bearer.Record, bool, error) {
		cancel2()
		return goodRecord(segment), true, nil
	})
	c, err := b.Authenticate(request(ctx2, segment))
	wantFail(t, "cancelled after", c, err, feed.ErrUntrustedSnapshot)

	// Also for a clean miss and a non-current record.
	ctx3, cancel3 := context.WithCancel(context.Background())
	d := newAuth(t, "", func(context.Context, bearer.Digest) (bearer.Record, bool, error) {
		cancel3()
		return bearer.Record{}, false, nil
	})
	c, err = d.Authenticate(request(ctx3, segment))
	wantFail(t, "cancelled after miss", c, err, feed.ErrUntrustedSnapshot)
}

func TestBearerGenerationChangeAndRevocationPerRequest(t *testing.T) {
	var mu sync.Mutex
	rec, found := goodRecord(segment), true
	var loads int
	a := newAuth(t, "", func(context.Context, bearer.Digest) (bearer.Record, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		loads++
		return rec, found, nil
	})
	set := func(r bearer.Record, f bool) { mu.Lock(); rec, found = r, f; mu.Unlock() }
	auth := func() (feed.Caller, error) { return a.Authenticate(request(context.Background(), segment)) }

	if c, err := auth(); err != nil || c.BearerRevision != "7" {
		t.Fatal("first request failed")
	}
	next := goodRecord(segment)
	next.BearerRevision = "8"
	set(next, true)
	if c, err := auth(); err != nil || c.BearerRevision != "8" {
		t.Error("generation change not visible on next request (cached?)")
	}
	revoked := next
	revoked.Current = false
	set(revoked, true)
	c, err := auth()
	wantFail(t, "revoked", c, err, feed.ErrUnauthenticated)
	set(bearer.Record{}, false)
	c, err = auth()
	wantFail(t, "gone", c, err, feed.ErrUnauthenticated)
	set(next, true)
	if _, err := auth(); err != nil {
		t.Error("restored credential must authenticate again")
	}
	if loads != 5 {
		t.Error("every request must perform exactly one lookup")
	}
}

func TestBearerUntrustedBackendRefusal(t *testing.T) {
	// A backend returning another subscription's digest for our segment is refused.
	other := goodRecord("other-segment")
	c, err := newAuth(t, "", fixed(other, true, nil)).Authenticate(request(context.Background(), segment))
	wantFail(t, "echo mismatch", c, err, feed.ErrUntrustedSnapshot)
}

func TestBearerFormattingIsRedacted(t *testing.T) {
	a := newAuth(t, probeID, fixed(bearer.Record{}, false, nil))
	d := expected(testKey(), segment)
	rec := goodRecord(segment)
	keyHex := hex.EncodeToString(testKey())
	digHex := hex.EncodeToString(d[:])
	digDec := fmt.Sprint([32]byte(d))
	probeDig := expected(testKey(), probeID)
	probeHex := hex.EncodeToString(probeDig[:])
	keyDec := fmt.Sprint([32]byte(testKey()))
	secrets := []string{keyHex, digHex, digDec, probeHex, keyDec, probeID, segment,
		strings.ToUpper(keyHex), strings.ToUpper(digHex), fmt.Sprint([]byte(testKey()))}
	var vals []any
	vals = append(vals, a, *a, d, &d, rec, &rec)
	for _, v := range vals {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T"} {
			out := fmt.Sprintf(verb, v)
			for _, s := range secrets {
				if strings.Contains(out, s) {
					t.Errorf("formatting verb %s leaks sensitive material", verb)
				}
			}
		}
		if out := fmt.Sprint(v); out == "" {
			t.Error("redacted output should still be non-empty")
		}
	}
	if _, ok := any(d).(fmt.Formatter); !ok {
		t.Error("Digest must implement fmt.Formatter on value receiver")
	}
	if _, ok := any(rec).(fmt.Formatter); !ok {
		t.Error("Record must implement fmt.Formatter on value receiver")
	}
	if _, ok := any(*a).(fmt.Formatter); !ok {
		t.Error("Authenticator must implement fmt.Formatter on value receiver")
	}
}

func TestBearerConcurrentAuthentication(t *testing.T) {
	segs := []string{"seg-a", "seg-b", "seg-c", "seg-d"}
	byDigest := map[bearer.Digest]string{}
	for _, s := range segs {
		byDigest[expected(testKey(), s)] = s
	}
	var loads atomic.Int64
	a := newAuth(t, probeID, func(_ context.Context, d bearer.Digest) (bearer.Record, bool, error) {
		loads.Add(1)
		s, ok := byDigest[d]
		if !ok {
			return bearer.Record{}, false, nil
		}
		return goodRecord(s), true, nil
	})
	const workers, iters = 16, 50
	var wg sync.WaitGroup
	var bad atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				s := segs[(w+i)%len(segs)]
				c, err := a.Authenticate(request(context.Background(), s))
				if err != nil || c.Kind != "FEED_BEARER" || !c.CredentialCurrent || c.AccountID != acctID {
					bad.Add(1)
				}
				if _, err := a.Authenticate(request(context.Background(), "unknown")); err != feed.ErrUnauthenticated {
					bad.Add(1)
				}
				if _, err := a.Authenticate(request(context.Background(), probeID)); err != feed.ErrUnauthenticated {
					bad.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Error("concurrent authentication produced wrong results")
	}
	if loads.Load() != workers*iters*2 {
		t.Error("unexpected lookup count (probe must skip lookup, no caching)")
	}
}
