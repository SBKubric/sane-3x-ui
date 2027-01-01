package pgread

import (
	"bytes"
	"context"
	"database/sql"
	"math"
	"slices"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// refreshAdmission is a live, read-only admission check of a staged usage
// refresh at the trusted moment at. It runs in its own repeatable-read,
// read-only transaction on reader, which is closed before it returns. It is a
// snapshot only: it promises no atomicity with any later transaction. For each
// token row the directory must be current and the newest checkpoint must be
// exactly the token's BEFORE (expected) or AFTER (expected+1) bytes, with the
// same sequence for both rows. The AFTER view must pass CatalogOwner (staged
// persisted usage proof, catalog, quota, coverage) in the same transaction, be
// enabled with no disable reasons or deferred rights and unexpired, and the
// fresh covered usage at at must equal the AFTER numeric usage exactly. It
// writes nothing. Every failure, including a panic, is false.
func refreshAdmission(ctx context.Context, reader *sql.DB, store *catalog.Store, r UsageRefresh, at time.Time) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if ctx == nil || reader == nil || store == nil || ctx.Err() != nil || !r.ready ||
		r.expected < 1 || r.expected >= math.MaxInt64 || at.IsZero() ||
		r.validFrom.IsZero() || at.Before(r.validFrom) || !at.Before(r.validUntil) {
		return false
	}
	for _, row := range r.rows {
		if !validScope(row.key) || row.key.AccountID == row.key.SubscriptionID ||
			len(row.before) == 0 || len(row.after) == 0 {
			return false
		}
	}
	if r.rows[0].key == r.rows[1].key {
		return false
	}

	tx, err := reader.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil || tx == nil {
		return false
	}
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback()
		}
	}()

	var seqs [2]int64
	for i, row := range r.rows {
		seq, raw, found := readCheckpoint(ctx, tx, row.key)
		if !found {
			return false
		}
		switch {
		case seq == r.expected && bytes.Equal(raw, row.before):
		case seq == r.expected+1 && bytes.Equal(raw, row.after):
		default:
			return false
		}
		seqs[i] = seq
		if !refreshRowLive(ctx, tx, store, r, row, at) {
			return false
		}
	}
	if seqs[0] != seqs[1] || ctx.Err() != nil {
		return false
	}
	done = true
	if tx.Commit() != nil || ctx.Err() != nil {
		return false
	}
	return true
}

// refreshRowLive validates one row's AFTER view against the live database in
// tx at the fixed moment at.
func refreshRowLive(ctx context.Context, tx *sql.Tx, store *catalog.Store, r UsageRefresh, row availabilityRow, at time.Time) bool {
	key := row.key
	view, cov, err := decodeCheckpoint(row.after, key, r.expected+1)
	if err != nil {
		return false
	}
	rc := view.Authority.Receipt
	if rc == nil || rc.AccountID != key.AccountID || rc.SubscriptionID != key.SubscriptionID ||
		rc.BearerRevision != key.BearerRevision || rc.Representation != key.Representation ||
		cov.Subscription != key.SubscriptionID || !validText(view.ObjectID) || !validDecimal(rc.Revision) {
		return false
	}
	if at.Before(rc.AsOf) || !at.Before(rc.ValidUntil) || at.Before(cov.VerifiedAt) || !at.Before(cov.ValidUntil) {
		return false
	}
	// The directory row was validated by readCheckpoint; only now is the
	// transient caller rebuilt, exactly as CheckpointOwner does.
	view.Authority.Caller = &feed.Caller{
		Kind:              "FEED_BEARER",
		AccountID:         rc.AccountID,
		SubscriptionID:    rc.SubscriptionID,
		BearerRevision:    rc.BearerRevision,
		CredentialCurrent: true,
	}
	view.Authority.Context.Now = at
	view.Authority.Context.WriterOnline = true
	view.Authority.Context.OfflineEntitlementConfirmed = false

	source := func(c context.Context, t *sql.Tx, k delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
		if c == nil || t != tx || k != key || c.Err() != nil {
			return handoff.OwnerView{}, pgusage.Coverage{}, fail
		}
		v, cv := cloneOwner(view, cov)
		return v, cv, nil
	}
	got, err := CatalogOwner(source, store, func() time.Time { return at })(ctx, tx, key)
	if err != nil || ctx.Err() != nil {
		return false
	}
	a := got.Authority
	g := a.Receipt
	if g == nil || !a.Entitlement.Enabled || len(a.Entitlement.DisableReasons) != 0 ||
		a.Entitlement.PendingDurationMs != "" || g.Header.PendingDurationMs != "" {
		return false
	}
	if e := a.Entitlement.ExpiresAt; e != nil && !at.Before(*e) {
		return false
	}
	if e := g.Header.ExpiresAt; e != nil && !at.Before(*e) {
		return false
	}
	// CoveredOwner alone admits higher live totals: require the fresh covered
	// read at the same moment to equal the approved AFTER usage exactly.
	approved := rc.Header.Usage
	if !numeric(approved) {
		return false
	}
	cc := cov
	cc.Reporters = slices.Clone(cov.Reporters)
	cur, err := pgusage.ReadCovered(ctx, tx, cc, at)
	if err != nil || ctx.Err() != nil || !numeric(cur) || !sameUsage(cur, approved) {
		return false
	}
	return true
}
