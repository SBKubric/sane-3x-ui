package pgread

import (
	"context"
	"database/sql"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// CatalogOwner is StoredOwner, unmodified, over a narrowing wrapper around
// source that adds only catalog restrictions. The wrapper resolves source once,
// verifies the caller and receipt against the full key, reads the catalog once
// through store.GetInTx in the same transaction, binds the snapshot to the key
// and coverage, and can only disable: a catalog that is retired, disabled or
// revoked forces a copied Entitlement.Enabled=false, and a positive snapshot
// must equal the owner's entitlement exactly (subscription, quota, no pending,
// nullable expiry and decimal revision) or the read is untrusted. Fences, the
// receipt, existing restrictions and expiry are never rewritten or removed.
// Clock, stored pair, epoch, coverage and the final quota fence are StoredOwner's.
// Any nil dependency or failure is zero and exactly feed.ErrUntrustedSnapshot.
func CatalogOwner(source CurrentOwner, store *catalog.Store, now func() time.Time) OwnerReader {
	if source == nil || store == nil {
		return func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, error) {
			return handoff.OwnerView{}, feed.ErrUntrustedSnapshot
		}
	}
	return StoredOwner(func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
		if ctx == nil || tx == nil || ctx.Err() != nil || !validScope(key) {
			return handoff.OwnerView{}, pgusage.Coverage{}, fail
		}
		view, cov, err := source(ctx, tx, key)
		if err != nil {
			return handoff.OwnerView{}, pgusage.Coverage{}, fail
		}
		view, cov = cloneOwner(view, cov)
		a := view.Authority
		c, rc := a.Caller, a.Receipt
		if c == nil || !c.CredentialCurrent || c.Kind != "FEED_BEARER" || c.AccountID != key.AccountID || c.SubscriptionID != key.SubscriptionID ||
			c.BearerRevision != key.BearerRevision ||
			rc == nil || rc.AccountID != key.AccountID || rc.SubscriptionID != key.SubscriptionID ||
			rc.BearerRevision != key.BearerRevision || rc.Representation != key.Representation ||
			!validDecimal(rc.Revision) || !validText(view.ObjectID) ||
			cov.Subscription != key.SubscriptionID || cov.Epoch > math.MaxInt64 {
			return handoff.OwnerView{}, pgusage.Coverage{}, fail
		}
		snap, err := store.GetInTx(ctx, tx, key.SubscriptionID)
		if err != nil || ctx.Err() != nil {
			return handoff.OwnerView{}, pgusage.Coverage{}, fail
		}
		if snap.AccountID != key.AccountID || snap.SubscriptionID != key.SubscriptionID ||
			snap.Epoch < 0 || uint64(snap.Epoch) != cov.Epoch {
			return handoff.OwnerView{}, pgusage.Coverage{}, fail
		}
		e := &view.Authority.Entitlement
		if !snap.Active || !snap.Enabled || snap.Revoked {
			e.Enabled = false // only ever narrows; reasons and expiry stay
			return view, cov, nil
		}
		if snap.Revision < 1 || e.SubscriptionID != snap.SubscriptionID || e.QuotaBytes != snap.QuotaBytes ||
			e.PendingDurationMs != "" || !sameExpiry(e.ExpiresAt, snap.ExpiresAt) ||
			e.EntitlementRevision != strconv.FormatInt(snap.Revision, 10) {
			return handoff.OwnerView{}, pgusage.Coverage{}, fail
		}
		return view, cov, nil
	}, now)
}

func sameExpiry(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// cloneOwner returns stable copies of everything the wrapper may hand on.
func cloneOwner(v handoff.OwnerView, cov pgusage.Coverage) (handoff.OwnerView, pgusage.Coverage) {
	a := v.Authority
	if a.Caller != nil {
		c := *a.Caller
		a.Caller = &c
	}
	if a.Receipt != nil {
		r := cloneReceipt(*a.Receipt)
		a.Receipt = &r
	}
	a.Entitlement.DisableReasons = slices.Clone(a.Entitlement.DisableReasons)
	if t := a.Entitlement.ExpiresAt; t != nil {
		c := *t
		a.Entitlement.ExpiresAt = &c
	}
	a.Profiles = maps.Clone(a.Profiles)
	a.Bindings = maps.Clone(a.Bindings)
	v.Authority = a
	cov.Reporters = slices.Clone(cov.Reporters)
	return v, cov
}
