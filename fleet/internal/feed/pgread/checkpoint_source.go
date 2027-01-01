package pgread

import (
	"context"
	"database/sql"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// checkpointSQL is the single statement. The transaction settings are checked in
// its WHERE clause (no row otherwise). The newest checkpoint of the exact scope
// is selected; prior_withdrawal is true if ANY row of that scope (including
// higher or malformed ones) is a withdrawal. directory_current requires the
// exact account/subscription/generation bearer row to exist, not revoked, no
// higher generation on the subscription (unsigned decimal by octet_length then
// "C" text, revoked or not) and no inconsistent account/subscription history.
const checkpointSQL = `SELECT c.sequence_no, c.withdrawn, c.evidence,
 EXISTS (
   SELECT 1 FROM fleet_feed.owner_checkpoint w
   WHERE w.account_id = $1::uuid AND w.subscription_id = $2::uuid
     AND w.bearer_revision = $3::text COLLATE pg_catalog."C" AND w.representation = $4::text COLLATE pg_catalog."C"
     AND w.withdrawn) AS prior_withdrawal,
 (EXISTS (
   SELECT 1 FROM fleet_feed.bearer_credential d
   WHERE d.account_id = $1::uuid AND d.subscription_id = $2::uuid
     AND d.bearer_revision = $3::text COLLATE pg_catalog."C" AND NOT d.revoked)
  AND NOT EXISTS (
   SELECT 1 FROM fleet_feed.bearer_credential h
   WHERE h.subscription_id = $2::uuid
     AND (octet_length(h.bearer_revision) > octet_length($3::text)
       OR (octet_length(h.bearer_revision) = octet_length($3::text)
         AND h.bearer_revision COLLATE pg_catalog."C" > $3::text COLLATE pg_catalog."C")))
  AND NOT EXISTS (
   SELECT 1 FROM fleet_feed.bearer_credential h
   WHERE (h.subscription_id = $2::uuid AND h.account_id <> $1::uuid)
      OR (h.account_id = $1::uuid AND h.subscription_id <> $2::uuid))) AS directory_current
FROM fleet_feed.owner_checkpoint c
WHERE c.account_id = $1::uuid AND c.subscription_id = $2::uuid
  AND c.bearer_revision = $3::text COLLATE pg_catalog."C" AND c.representation = $4::text COLLATE pg_catalog."C"
  AND current_setting('transaction_isolation') = 'repeatable read'
  AND current_setting('transaction_read_only') = 'on'
ORDER BY c.sequence_no DESC
LIMIT 1`

// CheckpointOwner is a CurrentOwner over the operator-provisioned
// fleet_feed.owner_checkpoint table, read only through the supplied transaction.
// See README.md. Every failure is zero and exactly feed.ErrUntrustedSnapshot.
func CheckpointOwner(now func() time.Time, online func(context.Context) bool) CurrentOwner {
	return func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (v handoff.OwnerView, cov pgusage.Coverage, err error) {
		defer func() {
			if recover() != nil || err != nil {
				v, cov, err = handoff.OwnerView{}, pgusage.Coverage{}, feed.ErrUntrustedSnapshot
			}
		}()
		if now == nil || online == nil || ctx == nil || tx == nil || ctx.Err() != nil || !validScope(key) ||
			key.AccountID == key.SubscriptionID {
			return v, cov, fail
		}
		if !online(ctx) || ctx.Err() != nil {
			return v, cov, fail
		}
		seq, raw, ok := readCheckpoint(ctx, tx, key)
		if !ok {
			return v, cov, fail
		}
		view, c, err := decodeCheckpoint(raw, key, seq)
		if err != nil {
			return v, cov, fail
		}
		rc := view.Authority.Receipt
		if rc == nil || rc.AccountID != key.AccountID || rc.SubscriptionID != key.SubscriptionID ||
			rc.BearerRevision != key.BearerRevision || rc.Representation != key.Representation ||
			c.Subscription != key.SubscriptionID {
			return v, cov, fail
		}
		t := now()
		if t.IsZero() || t.Before(rc.AsOf) || !t.Before(rc.ValidUntil) ||
			t.Before(c.VerifiedAt) || !t.Before(c.ValidUntil) {
			return v, cov, fail
		}
		// The directory row was checked by the same statement; only now is the
		// caller built, from the decoded privileged database record, whose exact
		// scope was checked against the key.
		view.Authority.Caller = &feed.Caller{
			Kind:              "FEED_BEARER",
			AccountID:         rc.AccountID,
			SubscriptionID:    rc.SubscriptionID,
			BearerRevision:    rc.BearerRevision,
			CredentialCurrent: true,
		}
		view.Authority.Context.Now = t
		view.Authority.Context.WriterOnline = true
		view.Authority.Context.OfflineEntitlementConfirmed = false
		if !online(ctx) || ctx.Err() != nil {
			return v, cov, fail
		}
		return view, c, nil
	}
}

// readCheckpoint runs the single query. ok is true only for exactly one row of
// the exact types, a newest non-withdrawn checkpoint with no withdrawal in the
// scope's history, nonempty evidence and a current directory row.
func readCheckpoint(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (seq int64, raw []byte, ok bool) {
	rows, err := tx.QueryContext(ctx, checkpointSQL, key.AccountID, key.SubscriptionID, key.BearerRevision, key.Representation)
	if err != nil || rows == nil {
		return 0, nil, false
	}
	var (
		n                int
		bad              bool
		withdrawn, prior bool
		directory        bool
		sq               int64
		ev               []byte
	)
	if cols, err := rows.Columns(); err != nil || len(cols) != 5 {
		bad = true
	}
	for !bad && rows.Next() {
		n++
		var a, b, c, d, e any
		if n > 1 || rows.Scan(&a, &b, &c, &d, &e) != nil {
			bad = true
			break
		}
		var ok1, ok2, ok3, ok4, ok5 bool
		sq, ok1 = a.(int64)
		withdrawn, ok2 = b.(bool)
		ev, ok3 = c.([]byte)
		prior, ok4 = d.(bool)
		directory, ok5 = e.(bool)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			bad = true
			break
		}
		ev = append([]byte(nil), ev...)
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if bad || iterErr != nil || closeErr != nil || n != 1 || ctx.Err() != nil {
		return 0, nil, false
	}
	if sq < 1 || withdrawn || prior || !directory || len(ev) == 0 || len(ev) > 4<<20 {
		return 0, nil, false
	}
	return sq, ev, true
}
