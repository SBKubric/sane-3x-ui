package bearer

import (
	"crypto/hmac"
	"fmt"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

// Initial is an opaque, digest-only registration token for the first bearer
// binding of a subscription. The zero value is invalid.
type Initial struct {
	digest Digest
	valid  bool
}

// Format redacts Initial under every fmt verb.
func (Initial) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// Digest returns the keyed digest and true only for a prepared Initial.
func (i Initial) Digest() (Digest, bool) {
	if !i.valid {
		return Digest{}, false
	}
	return i.digest, true
}

// PrepareInitial derives the digest of a previously approved opaque segment
// using the live configuration, with the same checks as Authenticate. It does
// no lookup and retains neither the segment nor the configuration.
func (a *Authenticator) PrepareInitial(segment string) (Initial, error) {
	if a == nil || a.lookup == nil || !validKey(a.key) {
		return Initial{}, feed.ErrUntrustedSnapshot
	}
	if !validSegment(segment) {
		return Initial{}, feed.ErrUnauthenticated
	}
	d, err := Derive(a.key, segment)
	if err != nil {
		return Initial{}, feed.ErrUnauthenticated
	}
	if a.hasProbe && hmac.Equal(d[:], a.probe[:]) {
		return Initial{}, feed.ErrUnauthenticated
	}
	return Initial{digest: d, valid: true}, nil
}
