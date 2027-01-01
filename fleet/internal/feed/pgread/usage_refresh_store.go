package pgread

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

// ActivateUsageRefresh appends the list and config usage checkpoints of a
// ready refresh token. It grants nothing and never reads publisher tables.
//
// Trust model: it performs TWO transactions on the same primary database with
// distinct pools and least-privilege roles. First a live admission read
// (refreshAdmission, on reader, read-only, closed before the next step) which
// re-verifies the directory, staged proof, fresh catalog authorization, quota,
// coverage and the exact approved usage; then the authority transaction, which
// performs only the checkpoint compare-and-swap. The admission snapshot is NOT
// atomic with the later authority transaction; the guard (online and clock
// sampled on every invocation, never touching a DB) brackets both and runs just
// before the inserts, also on exact replay, and before commit. Existing owner
// and quota checks at delivery remain in force. Any error before commit rolls
// back; a commit failure is ambiguous and reported like every other failure.
// Exact replay while the token is current succeeds only after a fresh
// admission. Every failure, cancellation or panic is exactly
// feed.ErrUntrustedSnapshot. ctx must carry a deadline.
func ActivateUsageRefresh(ctx context.Context, authority, reader *sql.DB, store *catalog.Store, r UsageRefresh, now func() time.Time, online func(context.Context) bool) (err error) {
	defer func() {
		if recover() != nil || err != nil {
			err = feed.ErrUntrustedSnapshot
		}
	}()
	if ctx == nil || authority == nil || reader == nil || store == nil ||
		now == nil || online == nil || authority == reader || ctx.Err() != nil {
		return fail
	}
	if dl, ok := ctx.Deadline(); !ok || dl.IsZero() {
		return fail
	}
	if !r.ready || r.expected < 1 || r.expected >= math.MaxInt64 ||
		r.validFrom.IsZero() || r.validUntil.IsZero() {
		return fail
	}
	var last time.Time
	guard := func() bool {
		if ctx.Err() != nil {
			return false
		}
		on := online(ctx)
		if ctx.Err() != nil || !on {
			return false
		}
		t := now()
		if ctx.Err() != nil || t.IsZero() {
			return false
		}
		if !last.IsZero() && t.Before(last) {
			return false
		}
		if t.Before(r.validFrom) || !t.Before(r.validUntil) {
			return false
		}
		last = t
		return true
	}
	if !guard() {
		return fail
	}
	at := last
	if !refreshAdmission(ctx, reader, store, r, at) || ctx.Err() != nil {
		return fail
	}
	if !guard() {
		return fail
	}
	return applyCheckpointRows(ctx, authority, r.expected, r.rows, guard)
}
