package pgread

import (
	"bytes"
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// availabilityLatestSQL selects the newest row of an exact scope and whether ANY
// row of that scope (whole history) is a withdrawal.
const availabilityLatestSQL = `SELECT c.sequence_no, c.withdrawn, c.evidence,
 EXISTS (
   SELECT 1 FROM fleet_feed.owner_checkpoint w
   WHERE w.account_id = $1::uuid AND w.subscription_id = $2::uuid
     AND w.bearer_revision = $3::text COLLATE pg_catalog."C" AND w.representation = $4::text COLLATE pg_catalog."C"
     AND w.withdrawn) AS prior_withdrawal
FROM fleet_feed.owner_checkpoint c
WHERE c.account_id = $1::uuid AND c.subscription_id = $2::uuid
  AND c.bearer_revision = $3::text COLLATE pg_catalog."C" AND c.representation = $4::text COLLATE pg_catalog."C"
ORDER BY c.sequence_no DESC
LIMIT 1`

// availabilityExactSQL selects the exact row at one sequence of a scope.
const availabilityExactSQL = `SELECT c.sequence_no, c.withdrawn, c.evidence
FROM fleet_feed.owner_checkpoint c
WHERE c.account_id = $1::uuid AND c.subscription_id = $2::uuid
  AND c.bearer_revision = $3::text COLLATE pg_catalog."C" AND c.representation = $4::text COLLATE pg_catalog."C"
  AND c.sequence_no = $5::bigint`

const availabilityInsertSQL = `INSERT INTO fleet_feed.owner_checkpoint
(account_id, subscription_id, bearer_revision, representation, sequence_no, withdrawn, evidence)
VALUES ($1::uuid, $2::uuid, $3::text, $4::text, $5::bigint, false, $6::bytea)`

// SetProfileAvailability atomically appends, for the list and config scopes of
// one subscription, the checkpoint that differs from the exact supplied BEFORE
// views only in one profile's availability. It grants nothing, reads nothing
// from a request and never searches below the newest row. The call either moves
// both scopes from (expected, before) to (expected+1, after) or, as an exact
// replay, finds both already at (expected+1, after) with the same previous
// before. Every other state, including any mixed one or any historical
// withdrawal, and every error, cancellation or panic is exactly
// feed.ErrUntrustedSnapshot with no cause. ctx must carry a deadline.
func SetProfileAvailability(ctx context.Context, db *sql.DB, list, config handoff.OwnerView, coverage pgusage.Coverage, expected int64, profileID, target string, now time.Time) (err error) {
	defer func() {
		if recover() != nil || err != nil {
			err = feed.ErrUntrustedSnapshot
		}
	}()
	if ctx == nil || db == nil || ctx.Err() != nil || expected < 1 || expected >= math.MaxInt64 {
		return fail
	}
	if dl, ok := ctx.Deadline(); !ok || dl.IsZero() {
		return fail
	}
	rows, err := availabilityRows(list, config, coverage, expected, profileID, target, now)
	if err != nil {
		return fail
	}
	return applyCheckpointRows(ctx, db, expected, rows, nil)
}

// applyCheckpointRows is the shared serializable transaction moving both
// scopes from (expected, before) to (expected+1, after), or accepting an exact
// replay. Every failure is fail. A non-nil guard must be fast, non-blocking and
// must not touch a database; it is called just before the inserts (also on an
// exact replay) and again immediately before commit, never after commit. A
// false result rolls back. A nil guard (availability path) is never called.
func applyCheckpointRows(ctx context.Context, db *sql.DB, expected int64, rows [2]availabilityRow, guard func() bool) error {
	for i := range rows {
		if !validScope(rows[i].key) || len(rows[i].before) == 0 || len(rows[i].after) == 0 {
			return fail
		}
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil || tx == nil {
		return fail
	}
	defer func() { _ = tx.Rollback() }()

	// Current state of both scopes, list first.
	var latest [2]int64
	for i := range rows {
		seq, ev, ok := availabilityLatest(ctx, tx, rows[i].key)
		if !ok {
			return fail
		}
		latest[i] = seq
		switch {
		case seq == expected && bytes.Equal(ev, rows[i].before):
		case seq == expected+1 && bytes.Equal(ev, rows[i].after):
		default:
			return fail
		}
	}
	if latest[0] != latest[1] {
		return fail
	}
	// The previous row must be the exact before in either state.
	for i := range rows {
		if !availabilityExact(ctx, tx, rows[i].key, expected, rows[i].before) {
			return fail
		}
	}
	if guard != nil && (!guard() || ctx.Err() != nil) {
		return fail
	}
	if latest[0] == expected {
		for i := range rows {
			k := rows[i].key
			res, err := tx.ExecContext(ctx, availabilityInsertSQL,
				k.AccountID, k.SubscriptionID, k.BearerRevision, k.Representation, expected+1, rows[i].after)
			if n, ok := affected(res, err); !ok || n != 1 {
				return fail
			}
		}
		for i := range rows {
			seq, ev, ok := availabilityLatest(ctx, tx, rows[i].key)
			if !ok || seq != expected+1 || !bytes.Equal(ev, rows[i].after) {
				return fail
			}
		}
	}
	if guard != nil && (!guard() || ctx.Err() != nil) {
		return fail
	}
	if ctx.Err() != nil || tx.Commit() != nil || ctx.Err() != nil {
		return fail
	}
	return nil
}

// availabilityLatest returns the newest row of the scope only if it is exactly
// one non-withdrawn row of the exact types and no row of the scope was ever a
// withdrawal. The result set is closed before return.
func availabilityLatest(ctx context.Context, tx *sql.Tx, k delivery.ReadKey) (int64, []byte, bool) {
	rows, err := tx.QueryContext(ctx, availabilityLatestSQL, k.AccountID, k.SubscriptionID, k.BearerRevision, k.Representation)
	if err != nil || rows == nil {
		return 0, nil, false
	}
	seq, wd, ev, prior, n, bad := int64(0), false, []byte(nil), false, 0, false
	if cols, err := rows.Columns(); err != nil || len(cols) != 4 {
		bad = true
	}
	for !bad && rows.Next() {
		n++
		var a, b, c, d any
		if n > 1 || rows.Scan(&a, &b, &c, &d) != nil {
			bad = true
			break
		}
		var ok1, ok2, ok3, ok4 bool
		seq, ok1 = a.(int64)
		wd, ok2 = b.(bool)
		ev, ok3 = c.([]byte)
		prior, ok4 = d.(bool)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			bad = true
			break
		}
		ev = append([]byte(nil), ev...)
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if bad || iterErr != nil || closeErr != nil || n != 1 || ctx.Err() != nil ||
		seq < 1 || wd || prior || len(ev) == 0 || len(ev) > 4<<20 {
		return 0, nil, false
	}
	return seq, ev, true
}

// availabilityExact reports whether the scope has exactly one non-withdrawn row
// at seq whose evidence equals want.
func availabilityExact(ctx context.Context, tx *sql.Tx, k delivery.ReadKey, seq int64, want []byte) bool {
	rows, err := tx.QueryContext(ctx, availabilityExactSQL, k.AccountID, k.SubscriptionID, k.BearerRevision, k.Representation, seq)
	if err != nil || rows == nil {
		return false
	}
	n, bad, match := 0, false, false
	if cols, err := rows.Columns(); err != nil || len(cols) != 3 {
		bad = true
	}
	for !bad && rows.Next() {
		n++
		var a, b, c any
		if n > 1 || rows.Scan(&a, &b, &c) != nil {
			bad = true
			break
		}
		s, ok1 := a.(int64)
		wd, ok2 := b.(bool)
		ev, ok3 := c.([]byte)
		if !ok1 || !ok2 || !ok3 || s != seq || wd {
			bad = true
			break
		}
		match = bytes.Equal(ev, want)
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	return !bad && iterErr == nil && closeErr == nil && n == 1 && match && ctx.Err() == nil
}
