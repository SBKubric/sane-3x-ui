// Package pgusage reads committed E07 directional byte totals for one fenced
// subscription epoch. It is a trusted internal storage primitive: it neither
// authorizes the caller nor proves reporter coverage or freshness, and it
// imports no database driver. See README.md.
package pgusage

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

// One statement, both aggregates scoped to the same subscription and epoch.
const querySQL = `SELECT l.subscription_id::text, l.epoch, l.spent,
       COALESCE(sum(e.up_bytes), 0)::text, COALESCE(sum(e.down_bytes), 0)::text, max(e.observed_at_ns)
FROM fleet_accounting.ledger l
LEFT JOIN fleet_accounting.usage_event e ON e.subscription_id = l.subscription_id AND e.epoch = l.epoch
WHERE l.subscription_id = $1::uuid AND l.epoch = $2
GROUP BY l.subscription_id, l.epoch, l.spent`

// Read returns the committed up/down totals of the (subscription, epoch)
// ledger bucket, as seen by tx. The caller owns tx (a REPEATABLE READ READ ONLY
// transaction) and must independently prove the fenced owner, reporter coverage
// and freshness before using a numeric result. ObservedAt is the newest event
// only. Totals below spent give USAGE_GAP; no events and zero spent give
// NOT_OBSERVED. Every failure is exactly feed.Usage{} and
// feed.ErrUntrustedSnapshot.
func Read(ctx context.Context, tx *sql.Tx, subscription string, epoch uint64, asOf time.Time) (feed.Usage, error) {
	if ctx == nil || tx == nil || ctx.Err() != nil || !validUUID(subscription) || epoch > math.MaxInt64 ||
		asOf.IsZero() || asOf.Before(time.Unix(0, 0)) {
		return feed.Usage{}, feed.ErrUntrustedSnapshot
	}
	u, ok := read(ctx, tx, subscription, int64(epoch), asOf)
	if !ok || ctx.Err() != nil {
		return feed.Usage{}, feed.ErrUntrustedSnapshot
	}
	return u, nil
}

func read(ctx context.Context, tx *sql.Tx, sub string, epoch int64, asOf time.Time) (feed.Usage, bool) {
	rows, err := tx.QueryContext(ctx, querySQL, sub, epoch)
	if err != nil || rows == nil {
		return feed.Usage{}, false
	}
	var (
		gotSub, upText, downText string
		gotEpoch, spent          int64
		newest                   sql.NullInt64
	)
	n := 0
	for rows.Next() {
		if n++; n > 1 {
			break
		}
		if rows.Scan(&gotSub, &gotEpoch, &spent, &upText, &downText, &newest) != nil {
			n = 2
			break
		}
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if n != 1 || iterErr != nil || closeErr != nil || gotSub != sub || gotEpoch != epoch || spent < 0 {
		return feed.Usage{}, false
	}
	return classify(uint64(spent), upText, downText, newest, asOf)
}

func classify(spent uint64, upText, downText string, newest sql.NullInt64, asOf time.Time) (feed.Usage, bool) {
	up, ok1 := parse(upText)
	down, ok2 := parse(downText)
	if !ok1 || !ok2 || up > spent || down > spent-up {
		return feed.Usage{}, false
	}
	var observed time.Time
	if newest.Valid {
		if newest.Int64 < 0 {
			return feed.Usage{}, false
		}
		observed = time.Unix(newest.Int64/1e9, newest.Int64%1e9).UTC()
		if observed.After(asOf) {
			return feed.Usage{}, false
		}
	} else if up != 0 || down != 0 {
		return feed.Usage{}, false
	}
	if up+down < spent {
		return feed.Usage{Reason: "USAGE_GAP"}, true
	}
	if !newest.Valid { // no events and spent == 0
		return feed.Usage{Reason: "NOT_OBSERVED"}, true
	}
	return feed.Usage{UpBytes: upText, DownBytes: downText, ObservedAt: observed}, true
}

// parse accepts only canonical unsigned decimal text that fits uint64.
func parse(s string) (uint64, bool) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	return v, err == nil
}

// validUUID: canonical lowercase, version 1-8, RFC variant.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		case 14:
			if c < '1' || c > '8' {
				return false
			}
		case 19:
			if c != '8' && c != '9' && c != 'a' && c != 'b' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return true
}
