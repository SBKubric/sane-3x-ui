package pgread

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strconv"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

const quotaLedgerSQL = `SELECT subscription_id::text, epoch, quota, spent, reserved, quarantined
FROM fleet_accounting.ledger WHERE subscription_id = $1::uuid AND epoch = $2::bigint`

const quotaExhausted = "QUOTA_EXHAUSTED"

// quotaGuard verifies, inside the caller's transaction, the one ledger row for
// the proof's subscription and epoch against the proof receipt quota and the
// independent current entitlement. It only ever adds QUOTA_EXHAUSTED (to a
// copy) when a finite ledger has spent exactly its quota; it never removes a
// restriction, grants anything or owns tx. Any mismatch or failure is
// zero,false.
func quotaGuard(ctx context.Context, tx *sql.Tx, p UsageProof, e feed.Entitlement) (feed.Entitlement, bool) {
	if ctx == nil || tx == nil || ctx.Err() != nil || !p.ok || p.epoch > math.MaxInt64 {
		return feed.Entitlement{}, false
	}
	sub := p.key.Scope.SubscriptionID
	q := e.QuotaBytes
	if sub == "" || e.SubscriptionID != sub || p.receipt.SubscriptionID != sub ||
		p.receipt.Header.QuotaBytes != q || (q != "" && !validDecimal(q)) {
		return feed.Entitlement{}, false
	}
	var quota int64
	if q != "" {
		n, err := strconv.ParseInt(q, 10, 64)
		if err != nil {
			return feed.Entitlement{}, false
		}
		quota = n
	}
	rows, err := tx.QueryContext(ctx, quotaLedgerSQL, sub, int64(p.epoch))
	if err != nil || rows == nil {
		return feed.Entitlement{}, false
	}
	var (
		n                               int
		rSub                            any
		rEpoch, rQuota                  any
		rSpent, rReserved, rQuarantined any
		bad                             bool
	)
	for rows.Next() {
		n++
		if n > 1 || rows.Scan(&rSub, &rEpoch, &rQuota, &rSpent, &rReserved, &rQuarantined) != nil {
			bad = true
			break
		}
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if bad || iterErr != nil || closeErr != nil || n != 1 || ctx.Err() != nil {
		return feed.Entitlement{}, false
	}
	gotSub, ok := rSub.(string)
	ep, okE := rEpoch.(int64)
	spent, okS := rSpent.(int64)
	res, okR := rReserved.(int64)
	qua, okQ := rQuarantined.(int64)
	if !ok || !okE || !okS || !okR || !okQ || gotSub != sub || ep != int64(p.epoch) ||
		spent < 0 || res < 0 || qua < 0 {
		return feed.Entitlement{}, false
	}
	out := e
	out.DisableReasons = slices.Clone(e.DisableReasons)
	if q == "" {
		if rQuota != nil || res != 0 || qua != 0 {
			return feed.Entitlement{}, false
		}
		return out, true
	}
	lq, okL := rQuota.(int64)
	if !okL || lq != quota || spent > quota || res > quota-spent || qua > quota-spent-res {
		return feed.Entitlement{}, false
	}
	if spent == quota && !slices.Contains(out.DisableReasons, quotaExhausted) {
		out.DisableReasons = append(out.DisableReasons, quotaExhausted)
	}
	return out, true
}
