package pgread

import (
	"fmt"
	"io"
	"math"
	"math/bits"
	"reflect"
	"strconv"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// UsageGeneration is one independently supplied, already acknowledged owner
// view pair (list and JSON config) with its exact coverage.
type UsageGeneration struct {
	List, Config handoff.OwnerView
	Coverage     pgusage.Coverage
}

// UsageRefresh is an opaque in-memory token. It carries only exact checkpoint
// row bytes and a validity window: no object bodies, sources, proofs or keys.
// It is neither wire nor durable, and it is not a grant. Only the staging step
// may mark it ready.
type UsageRefresh struct {
	rows                  [2]availabilityRow
	expected              int64
	validFrom, validUntil time.Time
	ready                 bool
}

// Format prints a fixed marker for every verb, including %#v.
func (UsageRefresh) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "usage-refresh(redacted)")
}

// refreshRows validates both generations and builds the exact [list, config]
// BEFORE (expected) and AFTER (expected+1) checkpoint rows. It does no I/O,
// never mutates inputs and returns a token that is never ready. Every failure
// is the zero token and exactly feed.ErrUntrustedSnapshot.
func refreshRows(before, after UsageGeneration, expected int64, now time.Time) (out UsageRefresh, err error) {
	defer func() {
		if recover() != nil {
			out, err = UsageRefresh{}, feed.ErrUntrustedSnapshot
		}
	}()
	fail := func() (UsageRefresh, error) { return UsageRefresh{}, feed.ErrUntrustedSnapshot }

	if expected < 1 || expected >= math.MaxInt64 || now.IsZero() || now.Before(time.Unix(0, 0)) {
		return fail()
	}
	gens := [2]*UsageGeneration{&before, &after}
	views := [2][2]handoff.OwnerView{{before.List, before.Config}, {after.List, after.Config}}

	// Identities: four distinct nonblank object IDs.
	ids := map[string]struct{}{}
	for _, g := range views {
		for _, v := range g {
			if !validText(v.ObjectID) {
				return fail()
			}
			ids[v.ObjectID] = struct{}{}
		}
	}
	if len(ids) != 4 {
		return fail()
	}

	expiry := time.Time{}
	note := func(t time.Time) {
		if expiry.IsZero() || t.Before(expiry) {
			expiry = t
		}
	}
	for gi, g := range views {
		cov := gens[gi].Coverage
		if now.Before(cov.VerifiedAt) || !now.Before(cov.ValidUntil) {
			return fail()
		}
		note(cov.ValidUntil)
		for vi, v := range g {
			a := v.Authority
			rc, c := a.Receipt, a.Caller
			if rc == nil || c == nil || c.Kind != "FEED_BEARER" || !c.CredentialCurrent ||
				c.AccountID != rc.AccountID || c.SubscriptionID != rc.SubscriptionID || c.BearerRevision != rc.BearerRevision ||
				!a.Context.WriterOnline || a.Context.OfflineEntitlementConfirmed ||
				!a.Entitlement.Enabled || len(a.Entitlement.DisableReasons) != 0 ||
				a.Entitlement.PendingDurationMs != "" || rc.Header.PendingDurationMs != "" {
				return fail()
			}
			if vi == 0 && (!validText(rc.Representation) || rc.Representation == handoff.JSONRepresentation) ||
				vi == 1 && rc.Representation != handoff.JSONRepresentation {
				return fail()
			}
			if rc.Header.QuotaBytes != a.Entitlement.QuotaBytes || a.Entitlement.SubscriptionID != rc.SubscriptionID ||
				cov.Subscription != rc.SubscriptionID {
				return fail()
			}
			if now.Before(rc.AsOf) || !now.Before(rc.ValidUntil) {
				return fail()
			}
			note(rc.ValidUntil)
			if e := rc.Header.ExpiresAt; e != nil {
				if !now.Before(*e) {
					return fail()
				}
				note(*e)
			}
			if e := a.Entitlement.ExpiresAt; e != nil {
				if !now.Before(*e) {
					return fail()
				}
				note(*e)
			}
			up, down, ok := urUsage(rc.Header.Usage)
			if !ok || rc.Header.Usage.ObservedAt.After(rc.AsOf) {
				return fail()
			}
			if q := a.Entitlement.QuotaBytes; q != "" {
				if !validDecimal(q) {
					return fail()
				}
				qn, perr := strconv.ParseUint(q, 10, 64)
				sum, carry := bits.Add64(up, down, 0)
				if perr != nil || carry != 0 || sum >= qn {
					return fail()
				}
			}
		}
	}

	// Within a generation: list and config differ only by representation.
	// Across generations: only revision, asOf, usage and object ID may change.
	for gi := range views {
		l, c := views[gi][0].Authority, views[gi][1].Authority
		if !urSameAuthority(l, c) {
			return fail()
		}
		lr, cr := *l.Receipt, *c.Receipt
		lr.Representation, cr.Representation = "", ""
		if !reflect.DeepEqual(lr, cr) {
			return fail()
		}
	}
	if !urSameAuthority(views[0][0].Authority, views[1][0].Authority) {
		return fail()
	}
	for vi := 0; vi < 2; vi++ {
		b, a := *views[0][vi].Authority.Receipt, *views[1][vi].Authority.Receipt
		if !validDecimal(b.Revision) || !validDecimal(a.Revision) || !urDecLess(b.Revision, a.Revision) ||
			!b.AsOf.Before(a.AsOf) || a.AsOf.After(now) || !b.ValidUntil.Equal(a.ValidUntil) {
			return fail()
		}
		bu, bd, ok1 := urUsage(b.Header.Usage)
		au, ad, ok2 := urUsage(a.Header.Usage)
		if !ok1 || !ok2 || au < bu || ad < bd || (au == bu && ad == bd) ||
			a.Header.Usage.ObservedAt.IsZero() || a.Header.Usage.ObservedAt.Before(b.Header.Usage.ObservedAt) ||
			a.Header.Usage.ObservedAt.After(a.AsOf) {
			return fail()
		}
		b.Revision, a.Revision = "", ""
		b.AsOf, a.AsOf = time.Time{}, time.Time{}
		b.Header.Usage.UpBytes, a.Header.Usage.UpBytes = "", ""
		b.Header.Usage.DownBytes, a.Header.Usage.DownBytes = "", ""
		b.Header.Usage.ObservedAt, a.Header.Usage.ObservedAt = time.Time{}, time.Time{}
		if !reflect.DeepEqual(b, a) {
			return fail()
		}
	}

	// Coverage: same bucket and window; same ordered reporters, floors only rise.
	bc, ac := before.Coverage, after.Coverage
	if bc.Subscription != ac.Subscription || bc.Epoch != ac.Epoch || !bc.VerifiedAt.Equal(ac.VerifiedAt) ||
		!bc.ValidUntil.Equal(ac.ValidUntil) || len(bc.Reporters) != len(ac.Reporters) || !keepsReporters(bc.Reporters, ac.Reporters) {
		return fail()
	}
	rose := false
	for i, br := range bc.Reporters {
		ar := ac.Reporters[i]
		if br.Chain != ar.Chain || br.Incarnation != ar.Incarnation || br.Node != ar.Node ||
			br.Assignment != ar.Assignment || br.Generation != ar.Generation || ar.MinAck < br.MinAck {
			return fail()
		}
		if ar.MinAck > br.MinAck {
			rose = true
		}
	}
	if !rose {
		return fail()
	}

	var rows [2]availabilityRow
	for i := 0; i < 2; i++ {
		bv, av := views[0][i], views[1][i]
		rc := av.Authority.Receipt
		bb, e1 := EncodeCheckpoint(bv, bc, expected)
		ab, e2 := EncodeCheckpoint(av, ac, expected+1)
		if e1 != nil || e2 != nil || len(bb) == 0 || len(ab) == 0 {
			return fail()
		}
		rows[i] = availabilityRow{key: delivery.ReadKey{AccountID: rc.AccountID, SubscriptionID: rc.SubscriptionID,
			BearerRevision: rc.BearerRevision, Representation: rc.Representation}, before: bb, after: ab}
	}
	if rows[0].key == rows[1].key || expiry.IsZero() || !now.Before(expiry) {
		return fail()
	}
	return UsageRefresh{rows: rows, expected: expected, validFrom: now, validUntil: expiry}, nil
}

// urUsage parses numeric usage counters.
func urUsage(u feed.Usage) (up, down uint64, ok bool) {
	if !validDecimal(u.UpBytes) || !validDecimal(u.DownBytes) {
		return 0, 0, false
	}
	up, e1 := strconv.ParseUint(u.UpBytes, 10, 64)
	down, e2 := strconv.ParseUint(u.DownBytes, 10, 64)
	return up, down, e1 == nil && e2 == nil
}

// urDecLess compares canonical unsigned decimals without casting.
func urDecLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// urSameAuthority compares everything durable and authoritative except the
// receipt and the transient context time.
func urSameAuthority(x, y feed.Authority) bool {
	if x.Caller == nil || y.Caller == nil {
		return false
	}
	return reflect.DeepEqual(*x.Caller, *y.Caller) && reflect.DeepEqual(x.Entitlement, y.Entitlement) &&
		reflect.DeepEqual(x.Profiles, y.Profiles) && reflect.DeepEqual(x.Bindings, y.Bindings) &&
		x.Context.CurrentAuthorityWatermark == y.Context.CurrentAuthorityWatermark &&
		x.Context.WriterOnline == y.Context.WriterOnline &&
		x.Context.OfflineEntitlementConfirmed == y.Context.OfflineEntitlementConfirmed
}
