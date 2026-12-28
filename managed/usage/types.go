// Package usage stores authenticated client-boundary deltas for a managed REAL.
// It does not collect usage, authenticate callers, activate managed mode or
// control access. See README.md for the trusted caller and transport contract.
package usage

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrInvalid  = errors.New("usage: invalid input")
	ErrScope    = errors.New("usage: outside authenticated scope")
	ErrStale    = errors.New("usage: stale authority or acknowledgement")
	ErrConflict = errors.New("usage: conflicting accounting state")
	ErrOverflow = errors.New("usage: integer overflow")
	ErrStorage  = errors.New("usage: inconsistent storage")
)

// Issuer identifies an independently authenticated assigned REAL. The stream
// key is (Chain, Incarnation); the other fields are its immutable fence.
type Issuer struct {
	Chain, Node, Assignment, Incarnation string
	Generation                           uint64
}

func (i Issuer) valid() bool {
	return validUUID(i.Chain) && validUUID(i.Node) && validUUID(i.Assignment) && validUUID(i.Incarnation)
}

func matchIssuer(a, b Issuer) error {
	if a.Chain != b.Chain || a.Node != b.Node {
		return ErrScope
	}
	if a != b {
		return ErrStale
	}
	return nil
}

// Reader identifies the one authenticated, client-perspective delta reader
// for a stream. ID is a non-secret stable ID, not an authentication credential.
type Reader struct {
	Issuer Issuer
	ID     string
}

func (r Reader) valid() bool { return r.Issuer.valid() && validID(r.ID) }

// Delta is one trusted sample, not cumulative counters. SourceID is the
// reader's stable, non-secret identity for this observation, including retries.
// LocalBinding is an opaque non-secret E05 binding ID, never a credential.
type Delta struct {
	SourceID, Subscription, LocalBinding, GrantID string
	Epoch, Up, Down                               uint64
	ObservedAt                                    time.Time
}

// QuotaMode explicitly distinguishes no-grant usage from finite usage.
type QuotaMode uint8

const (
	Unlimited QuotaMode = iota + 1
	Finite
)

// Binding is independently resolved by the caller for the observation (not
// constructed from Delta). Historical bindings are allowed only if verified
// for the same still-current issuer and the actual observation epoch.
type Binding struct {
	Issuer                     Issuer
	Subscription, LocalBinding string
	Epoch                      uint64
	Mode                       QuotaMode
	Grant                      *Grant
}

// Grant is the immutable part of an independently verified receipt. This
// store records consumed deltas, not grant admission, renewal or close.
type Grant struct {
	ID, Subscription    string
	Issuer              Issuer
	Epoch, Amount       uint64
	NotBefore, NotAfter time.Time
}

func validID(s string) bool { return s != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// Match C0's lowercase UUID spelling exactly, including its version and
// variant restrictions. Do not normalize spellings or accept Nil and Max.
func validUUID(s string) bool {
	if len(s) != 36 || s[14] < '1' || s[14] > '8' {
		return false
	}
	switch s[19] {
	case '8', '9', 'a', 'b':
	default:
		return false
	}
	for j := range len(s) {
		c := s[j]
		switch j {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

func validTime(t time.Time) bool {
	return !t.IsZero() && t.Year() >= 0 && t.Year() <= 9999
}
