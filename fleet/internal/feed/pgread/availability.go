package pgread

import (
	"maps"
	"math"
	"reflect"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// availabilityRow is one scope's exact BEFORE (expected) and AFTER (expected+1)
// checkpoint bytes for the paired availability change.
type availabilityRow struct {
	key           delivery.ReadKey
	before, after []byte
}

const (
	availabilityOn  = "AVAILABLE"
	availabilityOff = "UNAVAILABLE"
)

// availabilityRows validates both independently supplied BEFORE views and
// builds the exact encoded BEFORE/AFTER rows, list first, config second. It
// performs no I/O, never mutates its inputs and repairs nothing. Every failure
// is nil rows and exactly feed.ErrUntrustedSnapshot.
func availabilityRows(list, config handoff.OwnerView, coverage pgusage.Coverage, expected int64,
	profileID, target string, now time.Time) (rows [2]availabilityRow, err error) {
	defer func() {
		if recover() != nil {
			rows, err = [2]availabilityRow{}, feed.ErrUntrustedSnapshot
		}
	}()
	fail := func() ([2]availabilityRow, error) { return [2]availabilityRow{}, feed.ErrUntrustedSnapshot }

	var previous string
	switch target {
	case availabilityOn:
		previous = availabilityOff
	case availabilityOff:
		previous = availabilityOn
	default:
		return fail()
	}
	if expected <= 0 || expected >= math.MaxInt64 || !validText(profileID) || now.IsZero() {
		return fail()
	}
	la, ca := list.Authority, config.Authority
	lr, cr := la.Receipt, ca.Receipt
	if lr == nil || cr == nil || la.Caller == nil || ca.Caller == nil {
		return fail()
	}
	// Distinct, nonblank identities; the list is never the JSON representation.
	if !validText(list.ObjectID) || !validText(config.ObjectID) || list.ObjectID == config.ObjectID ||
		!validText(lr.Representation) || lr.Representation == handoff.JSONRepresentation ||
		cr.Representation != handoff.JSONRepresentation {
		return fail()
	}
	// Clocks: within receipt and coverage, before every expiry.
	unix0 := time.Unix(0, 0)
	if now.Before(unix0) || now.Before(lr.AsOf) || !now.Before(lr.ValidUntil) ||
		now.Before(coverage.VerifiedAt) || !now.Before(coverage.ValidUntil) {
		return fail()
	}
	for _, a := range []feed.Authority{la, ca} {
		if e := a.Receipt.Header.ExpiresAt; e != nil && !now.Before(*e) {
			return fail()
		}
		if e := a.Entitlement.ExpiresAt; e != nil && !now.Before(*e) {
			return fail()
		}
		if !a.Entitlement.Enabled || len(a.Entitlement.DisableReasons) != 0 {
			return fail()
		}
	}
	// Receipts equal but for representation; everything else is one common view.
	lrc, crc := *lr, *cr
	lrc.Representation, crc.Representation = "", ""
	if !reflect.DeepEqual(lrc, crc) || !reflect.DeepEqual(*la.Caller, *ca.Caller) ||
		!reflect.DeepEqual(la.Entitlement, ca.Entitlement) ||
		!reflect.DeepEqual(la.Profiles, ca.Profiles) || !reflect.DeepEqual(la.Bindings, ca.Bindings) ||
		la.Context.CurrentAuthorityWatermark != ca.Context.CurrentAuthorityWatermark ||
		la.Context.WriterOnline != ca.Context.WriterOnline ||
		la.Context.OfflineEntitlementConfirmed != ca.Context.OfflineEntitlementConfirmed {
		return fail()
	}
	p, ok := la.Profiles[profileID]
	if !ok || p.Scope.ProfileID != profileID || p.Scope.Protocol != "VLESS" ||
		p.Kind != "PROFILE" || p.Access != "ALLOW" || p.Availability != previous {
		return fail()
	}

	views := [2]handoff.OwnerView{list, config}
	for i := range views {
		v := views[i]
		a := v.Authority
		key := delivery.ReadKey{AccountID: a.Receipt.AccountID, SubscriptionID: a.Receipt.SubscriptionID,
			BearerRevision: a.Receipt.BearerRevision, Representation: a.Receipt.Representation}
		before, err := EncodeCheckpoint(v, coverage, expected)
		if err != nil || len(before) == 0 {
			return fail()
		}
		a.Profiles = maps.Clone(a.Profiles)
		np := a.Profiles[profileID]
		np.Availability = target
		a.Profiles[profileID] = np
		v.Authority = a
		after, err := EncodeCheckpoint(v, coverage, expected+1)
		if err != nil || len(after) == 0 {
			return fail()
		}
		rows[i] = availabilityRow{key: key, before: before, after: after}
	}
	if rows[0].key == rows[1].key {
		return fail()
	}
	return rows, nil
}
