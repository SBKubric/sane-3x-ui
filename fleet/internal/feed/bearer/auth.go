// Package bearer is an opt-in, defensive per-request authenticator for the
// managed feed. It registers no routes and holds no state besides a copied key.
package bearer

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

const domain = "fleet/feed/subid/v1"

// Digest is the keyed digest of an exact subscription segment.
type Digest [32]byte

// Record is the trusted current-lookup result.
type Record struct {
	Digest                                    Digest
	AccountID, SubscriptionID, BearerRevision string
	Current                                   bool
}

// Lookup is a trusted exact current lookup; expiry, revocation and generation
// must be enforced at the source on every call.
type Lookup func(context.Context, Digest) (Record, bool, error)

// Authenticator verifies the router-supplied segment on every request.
type Authenticator struct {
	key      []byte
	probe    Digest
	hasProbe bool
	lookup   Lookup
}

const redacted = "[REDACTED]"

// Format redacts Digest under every fmt verb.
func (Digest) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// Format redacts Record under every fmt verb.
func (Record) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// Format redacts Authenticator under every fmt verb.
func (Authenticator) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

func validKey(key []byte) bool {
	if len(key) != 32 {
		return false
	}
	for _, b := range key {
		if b != 0 {
			return true
		}
	}
	return false
}

func validSegment(s string) bool {
	if s == "" || s == "." || s == ".." ||
		strings.EqualFold(s, "@robot") || strings.EqualFold(s, "@monitoring") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

// Derive computes the keyed digest of the exact segment. It is meant for
// protected registration only and is not a credential API.
func Derive(key []byte, segment string) (Digest, error) {
	if !validKey(key) {
		return Digest{}, feed.ErrUntrustedSnapshot
	}
	if !validSegment(segment) {
		return Digest{}, feed.ErrUnauthenticated
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(domain))
	m.Write([]byte{0})
	m.Write([]byte(segment))
	var d Digest
	copy(d[:], m.Sum(nil))
	return d, nil
}

// New snapshots key and stores only the digest of the optional probe id.
func New(key []byte, probe string, lookup Lookup) (*Authenticator, error) {
	if !validKey(key) || lookup == nil {
		return nil, feed.ErrUntrustedSnapshot
	}
	a := &Authenticator{key: append([]byte(nil), key...), lookup: lookup}
	if probe != "" {
		d, err := Derive(a.key, probe)
		if err != nil {
			return nil, feed.ErrUntrustedSnapshot
		}
		a.probe, a.hasProbe = d, true
	}
	return a, nil
}

// Authenticate satisfies delivery.Authenticator. Every failure returns a zero
// caller and exactly one of the feed sentinels; lookup errors never propagate.
func (a *Authenticator) Authenticate(r *http.Request) (feed.Caller, error) {
	if a == nil || a.lookup == nil || !validKey(a.key) || r == nil {
		return feed.Caller{}, feed.ErrUntrustedSnapshot
	}
	ctx := r.Context()
	if ctx == nil || ctx.Err() != nil {
		return feed.Caller{}, feed.ErrUntrustedSnapshot
	}
	seg := r.PathValue("subid")
	if !validSegment(seg) {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	d, err := Derive(a.key, seg)
	if err != nil {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	if a.hasProbe && hmac.Equal(d[:], a.probe[:]) {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	rec, found, err := a.lookup(ctx, d)
	if err != nil || ctx.Err() != nil {
		return feed.Caller{}, feed.ErrUntrustedSnapshot
	}
	if !found {
		if rec != (Record{}) {
			return feed.Caller{}, feed.ErrUntrustedSnapshot
		}
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	if !hmac.Equal(rec.Digest[:], d[:]) || !validUUID(rec.AccountID) ||
		!validUUID(rec.SubscriptionID) || rec.AccountID == rec.SubscriptionID ||
		!validDecimal(rec.BearerRevision) {
		return feed.Caller{}, feed.ErrUntrustedSnapshot
	}
	if !rec.Current {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	return feed.Caller{
		Kind:              "FEED_BEARER",
		AccountID:         rec.AccountID,
		SubscriptionID:    rec.SubscriptionID,
		BearerRevision:    rec.BearerRevision,
		CredentialCurrent: true,
	}, nil
}

func validDecimal(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// validUUID: canonical lowercase, version 1-8, RFC variant.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		case 14:
			if c < '1' || c > '8' {
				return false
			}
		case 19:
			if c != '8' && c != '9' && c != 'a' && c != 'b' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return true
}
