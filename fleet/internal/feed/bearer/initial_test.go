package bearer_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/bearer"
)

// All values are synthetic and never printed by assertions.
const (
	iniSeg   = "synthetic-initial-seg-1"
	iniProbe = "synthetic-initial-probe-1"
)

type iniCtx = context.Context

func iniKey() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(0x40 + i)
	}
	return k
}

// iniExpect is an independent stdlib computation of the documented derivation.
func iniExpect(key []byte, seg string) [32]byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("fleet/feed/subid/v1"))
	m.Write([]byte{0})
	m.Write([]byte(seg))
	var d [32]byte
	copy(d[:], m.Sum(nil))
	return d
}

func iniAuth(t *testing.T, probe string, calls *int) *bearer.Authenticator {
	t.Helper()
	a, err := bearer.New(iniKey(), probe, func(iniCtx, bearer.Digest) (bearer.Record, bool, error) {
		*calls++
		return bearer.Record{}, false, nil
	})
	if err != nil || a == nil {
		t.Fatal("New failed for valid input")
	}
	return a
}

func iniDigest(t *testing.T, in bearer.Initial) [32]byte {
	t.Helper()
	d, ok := in.Digest()
	if !ok {
		t.Fatal("initial unexpectedly invalid")
	}
	return [32]byte(d)
}

func iniWantZero(t *testing.T, name string, in bearer.Initial, err, want error) {
	t.Helper()
	if err != want { // exact sentinel, never wrapped
		t.Errorf("%s: error is not the exact expected sentinel", name)
	}
	if d, ok := in.Digest(); ok || d != (bearer.Digest{}) {
		t.Errorf("%s: failed result must be the invalid zero Initial", name)
	}
}

func TestInitialMatchesIndependentHMACWithoutLookup(t *testing.T) {
	calls := 0
	a := iniAuth(t, iniProbe, &calls)
	for _, seg := range []string{iniSeg, "a", "A", "a b", "é", "@robotx", "x@robot", "..x", "a.b", strings.ToUpper(iniProbe), iniProbe + " "} {
		in, err := a.PrepareInitial(seg)
		if err != nil {
			t.Fatal("valid segment rejected")
		}
		if iniDigest(t, in) != iniExpect(iniKey(), seg) {
			t.Error("digest differs from independent HMAC")
		}
	}
	if calls != 0 {
		t.Errorf("lookup called %d times; registration must not look up", calls)
	}
	// Agrees with Derive and with Authenticate-time derivation.
	in, _ := a.PrepareInitial(iniSeg)
	want, _ := bearer.Derive(iniKey(), iniSeg)
	if got, ok := in.Digest(); !ok || got != want {
		t.Error("PrepareInitial differs from Derive")
	}
}

func TestInitialZeroIsInvalid(t *testing.T) {
	var in bearer.Initial
	if d, ok := in.Digest(); ok || d != (bearer.Digest{}) {
		t.Fatal("zero Initial must be invalid with zero digest")
	}
}

func TestInitialRejectsUntrustedAuthenticator(t *testing.T) {
	var nilA *bearer.Authenticator
	in, err := nilA.PrepareInitial(iniSeg)
	iniWantZero(t, "nil", in, err, feed.ErrUntrustedSnapshot)
	in, err = (&bearer.Authenticator{}).PrepareInitial(iniSeg)
	iniWantZero(t, "zero", in, err, feed.ErrUntrustedSnapshot)
	// Untrusted configuration wins even over an invalid segment.
	in, err = nilA.PrepareInitial("")
	iniWantZero(t, "nil+bad", in, err, feed.ErrUntrustedSnapshot)
}

func TestInitialRejectsInvalidAndProbeInput(t *testing.T) {
	calls := 0
	a := iniAuth(t, iniProbe, &calls)
	bad := []string{"", ".", "..", "a/b", "/", `a\b`, "\x00", "a\x01b", "a\x1fb", "a\x7f", "a\tb", "a\nb",
		"@robot", "@ROBOT", "@Robot", "@monitoring", "@MoNiToRiNg", iniProbe}
	for _, s := range bad {
		in, err := a.PrepareInitial(s)
		iniWantZero(t, "bad", in, err, feed.ErrUnauthenticated)
	}
	if calls != 0 {
		t.Error("lookup called on rejected input")
	}
	// Without a configured probe the same value is an ordinary segment.
	b := iniAuth(t, "", &calls)
	if _, err := b.PrepareInitial(iniProbe); err != nil {
		t.Error("segment equal to another config's probe must be accepted")
	}
}

func TestInitialDoesNotRetainConfig(t *testing.T) {
	calls := 0
	a := iniAuth(t, "", &calls)
	first, _ := a.PrepareInitial(iniSeg)
	// Different key → different digest; same config → stable, repeatable.
	b, _ := bearer.New(append([]byte{0xff}, iniKey()[1:]...), "", func(iniCtx, bearer.Digest) (bearer.Record, bool, error) {
		return bearer.Record{}, false, nil
	})
	other, _ := b.PrepareInitial(iniSeg)
	if iniDigest(t, first) == iniDigest(t, other) {
		t.Error("different keys must give different digests")
	}
	again, _ := a.PrepareInitial(iniSeg)
	if iniDigest(t, first) != iniDigest(t, again) {
		t.Error("derivation must be deterministic")
	}
}

func TestInitialFormattingRedactsEveryVerb(t *testing.T) {
	calls := 0
	a := iniAuth(t, "", &calls)
	in, err := a.PrepareInitial(iniSeg)
	if err != nil {
		t.Fatal("prepare failed")
	}
	d := iniDigest(t, in)
	secrets := []string{
		hex.EncodeToString(d[:]), strings.ToUpper(hex.EncodeToString(d[:])),
		base64.StdEncoding.EncodeToString(d[:]), base64.RawURLEncoding.EncodeToString(d[:]),
		fmt.Sprint(d), fmt.Sprint(d[:]), string(d[:]), iniSeg,
	}
	type wrap struct{ I bearer.Initial }
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T"} {
		for _, arg := range []any{in, &in, wrap{in}, []bearer.Initial{in}, map[string]bearer.Initial{"k": in}} {
			out := fmt.Sprintf(verb, arg)
			for _, s := range secrets {
				if s != "" && strings.Contains(out, s) {
					t.Fatalf("verb %s discloses initial state", verb)
				}
			}
		}
	}
	if out := fmt.Sprintf("%v", in); !strings.Contains(out, "REDACTED") {
		t.Error("expected redaction marker")
	}
	// Errors never carry segment or digest either.
	_, err = a.PrepareInitial("a/b")
	if err == nil || strings.Contains(err.Error(), "a/b") {
		t.Error("error must be a bare sentinel")
	}
}
