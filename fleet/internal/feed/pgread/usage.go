package pgread

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// UsageProof is an in-process, non-durable record that one acknowledged
// receipt's numeric usage header was confirmed against covered committed totals
// at its publication time. It is frozen by value (including the receipt expiry
// and the expected reporters), is never serialized or cached, and is never a
// grant. The zero value is invalid.
type UsageProof struct {
	ok        bool
	key       handoff.PublicationKey
	receipt   feed.Receipt
	epoch     uint64
	reporters []pgusage.Reporter
}

// ConfirmUsage is for trusted publication time only. The caller supplies an
// independently confirmed receipt and coverage, and must retain the proof only
// after the publication succeeded. It is not a time-travel query: the totals
// read at receipt.AsOf must be contemporaneous and must equal the receipt's
// numeric header usage exactly. It neither opens nor ends tx. Every failure is
// zero and feed.ErrUntrustedSnapshot.
func ConfirmUsage(ctx context.Context, tx *sql.Tx, key handoff.PublicationKey, receipt *feed.Receipt, coverage pgusage.Coverage) (UsageProof, error) {
	p, ok := confirm(ctx, tx, key, receipt, coverage)
	if !ok {
		return UsageProof{}, feed.ErrUntrustedSnapshot
	}
	return p, nil
}

func confirm(ctx context.Context, tx *sql.Tx, key handoff.PublicationKey, rc *feed.Receipt, cov pgusage.Coverage) (UsageProof, bool) {
	if ctx == nil || tx == nil || ctx.Err() != nil || rc == nil ||
		!validScope(key.Scope) || !validDecimal(key.Revision) || !validText(key.ObjectID) {
		return UsageProof{}, false
	}
	r := cloneReceipt(*rc)
	if r.AccountID != key.Scope.AccountID || r.SubscriptionID != key.Scope.SubscriptionID ||
		r.BearerRevision != key.Scope.BearerRevision || r.Representation != key.Scope.Representation ||
		r.Revision != key.Revision || !validDecimal(r.AuthorityWatermark) ||
		r.AsOf.IsZero() || r.ValidUntil.IsZero() || !r.AsOf.Before(r.ValidUntil) ||
		(r.Header.ExpiresAt != nil && (r.Header.ExpiresAt.IsZero() || !r.Header.ExpiresAt.After(r.AsOf))) ||
		cov.Subscription != key.Scope.SubscriptionID || cov.ValidUntil.Before(r.ValidUntil) {
		return UsageProof{}, false
	}
	cov.Reporters = slices.Clone(cov.Reporters)
	u, err := pgusage.ReadCovered(ctx, tx, cov, r.AsOf)
	if err != nil || ctx.Err() != nil || !numeric(u) || !sameUsage(u, r.Header.Usage) {
		return UsageProof{}, false
	}
	return UsageProof{ok: true, key: key, receipt: r, epoch: cov.Epoch, reporters: cov.Reporters}, true
}

// UsageSource is the trusted owner's per-read resolution, using only the given
// transaction. It must independently revalidate entitlement, scope, the fenced
// epoch and reporter completeness, and return the owner view with the retained
// proof and the current coverage. None of these is taken from the request.
type UsageSource func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, UsageProof, pgusage.Coverage, error)

// CoveredOwner returns an OwnerReader that admits the source's owner view only
// while the proof's publication is still current and its covered totals have
// not regressed. It never updates the snapshot or header and never replaces
// owner fields; entitlement, revocation, authentication and projection stay
// with the source and delivery. now must be the same trusted clock delivery
// uses for Context.Now, which delivery overwrites; the source's Context.Now is
// ignored. The result is non-nil and fails closed for nil dependencies. Every
// failure is zero and feed.ErrUntrustedSnapshot.
func CoveredOwner(source UsageSource, now func() time.Time) OwnerReader {
	return func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, error) {
		v, ok := coveredOwner(ctx, tx, key, source, now)
		if !ok {
			return handoff.OwnerView{}, feed.ErrUntrustedSnapshot
		}
		return v, nil
	}
}

func coveredOwner(ctx context.Context, tx *sql.Tx, key delivery.ReadKey, source UsageSource, now func() time.Time) (handoff.OwnerView, bool) {
	if ctx == nil || tx == nil || ctx.Err() != nil || !validScope(key) || source == nil || now == nil {
		return handoff.OwnerView{}, false
	}
	view, p, cov, err := source(ctx, tx, key)
	if err != nil || ctx.Err() != nil || !p.ok {
		return handoff.OwnerView{}, false
	}
	rc := view.Authority.Receipt
	if rc == nil || !validText(view.ObjectID) || p.key.Scope != key ||
		p.key.ObjectID != view.ObjectID || p.key.Revision != rc.Revision ||
		!sameReceipt(*rc, p.receipt) ||
		view.Authority.Context.CurrentAuthorityWatermark != p.receipt.AuthorityWatermark ||
		cov.Subscription != key.SubscriptionID || cov.Epoch != p.epoch ||
		cov.ValidUntil.Before(p.receipt.ValidUntil) || !keepsReporters(p.reporters, cov.Reporters) {
		return handoff.OwnerView{}, false
	}
	t := now()
	if t.IsZero() || t.Before(p.receipt.AsOf) || !t.Before(p.receipt.ValidUntil) {
		return handoff.OwnerView{}, false
	}
	cur, err := pgusage.ReadCovered(ctx, tx, cov, t)
	base := p.receipt.Header.Usage
	if err != nil || ctx.Err() != nil || !numeric(cur) ||
		decLess(cur.UpBytes, base.UpBytes) || decLess(cur.DownBytes, base.DownBytes) ||
		cur.ObservedAt.Before(base.ObservedAt) {
		return handoff.OwnerView{}, false
	}
	t2 := now()
	if t2.Before(t) || !t2.Before(p.receipt.ValidUntil) || ctx.Err() != nil {
		return handoff.OwnerView{}, false
	}
	return view, true
}

// keepsReporters: every original stream is present with the same identity and
// generation and a floor no lower. Additional streams and reordering are fine.
func keepsReporters(orig, cur []pgusage.Reporter) bool {
	type streamKey struct{ chain, incarnation string }
	byKey := make(map[streamKey]pgusage.Reporter, len(cur))
	for _, c := range cur {
		k := streamKey{c.Chain, c.Incarnation}
		if _, dup := byKey[k]; dup {
			return false
		}
		byKey[k] = c
	}
	seen := make(map[streamKey]struct{}, len(orig))
	for _, o := range orig {
		k := streamKey{o.Chain, o.Incarnation}
		if _, dup := seen[k]; dup {
			return false
		}
		seen[k] = struct{}{}
		c, ok := byKey[k]
		if !ok {
			return false
		}
		if c.Node != o.Node || c.Assignment != o.Assignment || c.Generation != o.Generation || c.MinAck < o.MinAck {
			return false
		}
	}
	return true
}

func cloneReceipt(r feed.Receipt) feed.Receipt {
	if e := r.Header.ExpiresAt; e != nil {
		t := *e
		r.Header.ExpiresAt = &t
	}
	return r
}

func numeric(u feed.Usage) bool {
	return u.Reason == "" && validDecimal(u.UpBytes) && validDecimal(u.DownBytes) && !u.ObservedAt.IsZero()
}

func sameUsage(a, b feed.Usage) bool {
	return a.UpBytes == b.UpBytes && a.DownBytes == b.DownBytes && a.Reason == b.Reason && a.ObservedAt.Equal(b.ObservedAt)
}

func sameReceipt(a, b feed.Receipt) bool {
	ha, hb := a.Header, b.Header
	if (ha.ExpiresAt == nil) != (hb.ExpiresAt == nil) || (ha.ExpiresAt != nil && !ha.ExpiresAt.Equal(*hb.ExpiresAt)) {
		return false
	}
	return a.AccountID == b.AccountID && a.SubscriptionID == b.SubscriptionID && a.Revision == b.Revision &&
		a.Representation == b.Representation && a.AuthorityWatermark == b.AuthorityWatermark &&
		a.BearerRevision == b.BearerRevision && a.AsOf.Equal(b.AsOf) && a.ValidUntil.Equal(b.ValidUntil) &&
		ha.QuotaBytes == hb.QuotaBytes && ha.PendingDurationMs == hb.PendingDurationMs && sameUsage(ha.Usage, hb.Usage)
}

// decLess compares canonical unsigned decimals numerically.
func decLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}
