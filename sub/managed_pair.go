package sub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	profile "github.com/coinman-dev/3ax-ui/v2/managed/profile"
)

// ErrManagedPair is the only error PrepareManagedPair returns. It never carries
// input, material or cause.
var ErrManagedPair = errors.New("managed profile unavailable")

// PairApproval is a trusted, independently approved publication input. It is
// never derived from PairMaterial. Times must be canonical UTC without a
// monotonic reading. EdgeHost and DisplayName are supplied by the trusted owner;
// DNS syntax alone is not proof of public reachability. PublicEntryRef must be
// non-empty and at most 256 bytes (pairMaxEntryRef).
type PairApproval struct {
	Binding                                                  profile.ConfigBinding
	Ack                                                      profile.ProfileAck
	PublicEntryRef, PublishedRevision, EdgeHost, DisplayName string
	EdgePort                                                 int
	VerifiedAt, ValidUntil                                   time.Time
}

// PairMaterial is protected source output. The source itself must deliver bytes
// bound to Approval; this package invents no credential proof. Approval must
// echo the approved value exactly. Like ProfilePair, only encoding/json and
// direct fmt formatting are protected; no general serialization guarantee.
type PairMaterial struct {
	Approval                          PairApproval `json:"-"`
	ClientID, ServerName, Fingerprint string       `json:"-"`
	ALPN                              []string     `json:"-"`
}

// PairSource loads material for one approval. It is called at most once, with
// no locks held, and must not be trusted to keep the approval current.
type PairSource func(context.Context, PairApproval) (PairMaterial, error)

// ProfilePair is the local publication-time result. It holds protected client
// material. Only encoding/json (fields are tagged "-") and direct fmt
// formatting (String, GoString, Format) are protected; there is no general
// serialization guarantee for other encoders, reflection or field access.
type ProfilePair struct {
	Approval PairApproval `json:"-"`
	Link     string       `json:"-"`
	JSON     string       `json:"-"`
}

const (
	pairRedacted    = "managed.ProfilePair{redacted}"
	pairMatRedacted = "managed.PairMaterial{redacted}"
	pairMaxEntryRef = 256
	pairMaxRevision = 128
	pairMaxDisplay  = 256
	pairMaxHost     = 253
	pairMaxLabel    = 63
)

func (ProfilePair) String() string                { return pairRedacted }
func (ProfilePair) GoString() string              { return pairRedacted }
func (PairMaterial) String() string               { return pairMatRedacted }
func (PairMaterial) GoString() string             { return pairMatRedacted }
func (p ProfilePair) Format(s fmt.State, _ rune)  { _, _ = s.Write([]byte(pairRedacted)) }
func (m PairMaterial) Format(s fmt.State, _ rune) { _, _ = s.Write([]byte(pairMatRedacted)) }

// PrepareManagedPair builds one VLESS link/JSON pair for an approval whose
// CURRENT adapter export equals the approval exactly, both before and after a
// single independent load and render. The context must be live and carry a
// deadline. Any failure, panic, cancellation, expiry or retirement yields a
// zero pair and exactly ErrManagedPair. The caller holds no lock here; the
// callback runs without any lock held by this function.
func PrepareManagedPair(ctx context.Context, adapter *profile.Adapter, approved PairApproval, load PairSource, now func() time.Time) (pair ProfilePair, err error) {
	defer func() {
		if recover() != nil {
			pair, err = ProfilePair{}, ErrManagedPair
		}
	}()
	pair, err = prepareManagedPair(ctx, adapter, approved, load, now)
	if err != nil {
		return ProfilePair{}, ErrManagedPair
	}
	return pair, nil
}

func prepareManagedPair(ctx context.Context, adapter *profile.Adapter, approved PairApproval, load PairSource, now func() time.Time) (ProfilePair, error) {
	if ctx == nil || adapter == nil || load == nil || now == nil || ctx.Err() != nil {
		return ProfilePair{}, ErrManagedPair
	}
	if _, ok := ctx.Deadline(); !ok || !pairApprovalValid(approved) {
		return ProfilePair{}, ErrManagedPair
	}
	t0 := now()
	if ctx.Err() != nil || !pairWindow(approved, t0) || !pairCurrent(adapter, approved) || ctx.Err() != nil {
		return ProfilePair{}, ErrManagedPair
	}
	material, err := load(ctx, approved)
	if err != nil || ctx.Err() != nil || material.Approval != approved {
		return ProfilePair{}, ErrManagedPair
	}
	if !pairCurrent(adapter, approved) || ctx.Err() != nil {
		return ProfilePair{}, ErrManagedPair
	}
	link, config, err := renderManagedPair(material)
	if err != nil || link == "" || config == "" || ctx.Err() != nil {
		return ProfilePair{}, ErrManagedPair
	}
	t1 := now()
	if ctx.Err() != nil || t1.IsZero() || t1.UTC().Before(t0.UTC()) || !pairWindow(approved, t1) || !pairCurrent(adapter, approved) || ctx.Err() != nil {
		return ProfilePair{}, ErrManagedPair
	}
	return ProfilePair{Approval: approved, Link: link, JSON: config}, nil
}

// pairCurrent requires the adapter's current export to equal the approval.
func pairCurrent(adapter *profile.Adapter, a PairApproval) bool {
	exp, err := adapter.Export(a.Binding.Key)
	return err == nil && exp.ProfileAck == a.Ack &&
		exp.ProfileDescriptor.ConfigRef == a.Binding.ConfigRef &&
		exp.ProfileDescriptor.Scope == a.Binding.Key.Scope
}

// pairWindow checks ACK.VerifiedAt <= approved.VerifiedAt <= now < ValidUntil.
func pairWindow(a PairApproval, now time.Time) bool {
	if now.IsZero() {
		return false
	}
	n := now.UTC()
	return !a.Ack.VerifiedAt.After(a.VerifiedAt) && !a.VerifiedAt.After(n) && n.Before(a.ValidUntil)
}

func pairCanonicalTime(t time.Time) bool { return !t.IsZero() && t == t.UTC() }

func pairApprovalValid(a PairApproval) bool {
	k := a.Binding.Key
	if a.Binding == (profile.ConfigBinding{}) || a.Binding.ConfigRef == "" || k.Scope.Protocol != "VLESS" ||
		a.Ack.Status != "APPLIED" || a.Ack.EffectiveAccess != profile.Allow ||
		!pairCanonicalTime(a.Ack.VerifiedAt) || !pairCanonicalTime(a.VerifiedAt) || !pairCanonicalTime(a.ValidUntil) ||
		a.Ack.VerifiedAt.After(a.VerifiedAt) || !a.VerifiedAt.Before(a.ValidUntil) {
		return false
	}
	if !pairOpaque(a.PublicEntryRef) || !pairRevision(a.PublishedRevision) || !pairDNS(a.EdgeHost) ||
		a.EdgePort < 1 || a.EdgePort > 65535 || !pairDisplay(a.DisplayName) {
		return false
	}
	return true
}

func pairOpaque(s string) bool {
	if s == "" || len(s) > pairMaxEntryRef || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func pairRevision(s string) bool {
	if s == "" || len(s) > pairMaxRevision || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func pairDisplay(s string) bool {
	if s == "" || len(s) > pairMaxDisplay || !utf8.ValidString(s) || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// pairDNS accepts only lower-case canonical multi-label ASCII DNS names: no IP
// literal, numeric-only last label, localhost (or subdomain), trailing dot,
// colon, whitespace or control. It does not look anything up.
func pairDNS(host string) bool {
	if host == "" || len(host) > pairMaxHost {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > pairMaxLabel || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	last := labels[len(labels)-1]
	numeric := true
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			numeric = false
			break
		}
	}
	if numeric || last == "localhost" {
		return false
	}
	return true
}
