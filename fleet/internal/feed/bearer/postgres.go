package bearer

import (
	"context"
	"crypto/hmac"
	"database/sql"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

// postgresQuery is the single statement per lookup. Current means: not revoked
// and no higher stored generation on the subscription (revoked or not).
// Generations compare as unsigned decimals by (octet_length, "C" text), never
// as numbers. inconsistent is true when the stored history binds the same
// subscription to another account or the same account to another subscription.
const postgresQuery = `SELECT c.digest, c.account_id::text, c.subscription_id::text, c.bearer_revision,
 (NOT c.revoked AND NOT EXISTS (
   SELECT 1 FROM fleet_feed.bearer_credential h
   WHERE h.subscription_id = c.subscription_id
     AND (octet_length(h.bearer_revision) > octet_length(c.bearer_revision)
       OR (octet_length(h.bearer_revision) = octet_length(c.bearer_revision)
         AND h.bearer_revision COLLATE pg_catalog."C" > c.bearer_revision COLLATE pg_catalog."C")))) AS current,
 EXISTS (
   SELECT 1 FROM fleet_feed.bearer_credential h
   WHERE (h.subscription_id = c.subscription_id AND h.account_id <> c.account_id)
      OR (h.account_id = c.account_id AND h.subscription_id <> c.subscription_id)) AS inconsistent
FROM fleet_feed.bearer_credential c
WHERE c.digest = $1
LIMIT 2`

// Postgres returns a trusted Lookup backed by the persistent bearer directory.
// Every call issues one fresh parameterized statement on db; nothing is cached.
// All failures collapse to feed.ErrUntrustedSnapshot without detail.
func Postgres(db *sql.DB) Lookup {
	return func(ctx context.Context, d Digest) (Record, bool, error) {
		rec, found, ok := postgresLookup(db, ctx, d)
		if !ok {
			return Record{}, false, feed.ErrUntrustedSnapshot
		}
		return rec, found, nil
	}
}

func postgresLookup(db *sql.DB, ctx context.Context, d Digest) (rec Record, found, ok bool) {
	if db == nil || ctx == nil || ctx.Err() != nil {
		return Record{}, false, false
	}
	rows, err := db.QueryContext(ctx, postgresQuery, d[:])
	if err != nil {
		return Record{}, false, false
	}
	var (
		n     int
		r     Record
		bad   bool
		incon bool
	)
	for rows.Next() {
		n++
		if n > 1 {
			bad = true
			break
		}
		var a, b, c, e, f, g any
		if rows.Scan(&a, &b, &c, &e, &f, &g) != nil {
			bad = true
			break
		}
		dg, ok1 := a.([]byte)
		acc, ok2 := b.(string)
		sub, ok3 := c.(string)
		rev, ok4 := e.(string)
		cur, ok5 := f.(bool)
		inc, ok6 := g.(bool)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || len(dg) != len(d) {
			bad = true
			break
		}
		copy(r.Digest[:], dg)
		r.AccountID, r.SubscriptionID, r.BearerRevision, r.Current = acc, sub, rev, cur
		incon = inc
	}
	if rows.Err() != nil {
		bad = true
	}
	if rows.Close() != nil {
		bad = true
	}
	if bad || ctx.Err() != nil {
		return Record{}, false, false
	}
	if n == 0 {
		return Record{}, false, true
	}
	if incon || !hmac.Equal(r.Digest[:], d[:]) || !validUUID(r.AccountID) ||
		!validUUID(r.SubscriptionID) || r.AccountID == r.SubscriptionID ||
		!validDecimal(r.BearerRevision) {
		return Record{}, false, false
	}
	return r, true, true
}
