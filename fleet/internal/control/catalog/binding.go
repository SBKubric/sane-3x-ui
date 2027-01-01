package catalog

import (
	"context"
	"crypto/hmac"
	"database/sql"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/operations"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/bearer"
)

// CreateBoundSubscription authorizes creation together with the initial bearer
// binding. It is a capability only; it never implies CreateSubscription.
const CreateBoundSubscription Action = "SUBSCRIPTION_CREATE_BOUND"

const boundDomain = "fleet:catalog:subscription-create-bound:v1\x00"

const initialRevision = "1"

// CreateWithBearer is Create plus registration of the initial bearer digest in
// the same transaction. An invalid Initial is ErrInvalid before authorization.
// A replay returns the original receipt only; it never mutates or restores the
// binding and is not a grant. Using the same key with a different digest, or
// switching between Create and CreateWithBearer, is ErrIdempotencyConflict.
func (s *Store) CreateWithBearer(ctx context.Context, key string, r Request, initial bearer.Initial) (Receipt, bool, error) {
	if !s.live(ctx) {
		return Receipt{}, false, ErrUnavailable
	}
	in, err := r.parse()
	digest, ok := initial.Digest()
	if err != nil || !ok || !uuidRE.MatchString(key) {
		return Receipt{}, false, ErrInvalid
	}
	b := append([]byte(boundDomain), in.hash[:]...)
	b = append(b, digest[:]...)
	in.hash = operations.Fingerprint(b)
	in.bound, in.digest = true, [32]byte(digest)

	scope, err := s.scope(ctx, CreateBoundSubscription, "")
	if err != nil {
		return Receipt{}, false, err
	}
	rc, replayed, err := s.create(ctx, scope, key, in)
	if err != nil {
		return Receipt{}, false, fixed(err)
	}
	return rc, replayed, nil
}

// bindingRows reads every credential row that mentions either ID. It returns
// the total number of rows, the number of those not revoked (live), whether the
// original generation-1 row for digest is present (orig; revoked or not), and
// ok, which is false on any read or close error or if any row contradicts
// (acc, sub) or the digest's original revision. On !ok all other results are
// zero.
func bindingRows(ctx context.Context, tx *sql.Tx, acc, sub string, digest [32]byte) (total int, orig bool, live int, ok bool) {
	rows, err := tx.QueryContext(ctx, `SELECT digest, account_id::text, subscription_id::text, bearer_revision, revoked
FROM fleet_feed.bearer_credential WHERE account_id = $1 OR subscription_id = $1 OR account_id = $2 OR subscription_id = $2`, acc, sub)
	if err != nil {
		return 0, false, 0, false
	}
	defer func() {
		if rows.Close() != nil {
			total, orig, live, ok = 0, false, 0, false
		}
	}()
	for rows.Next() {
		var d []byte
		var a, s, rev string
		var revoked bool
		if rows.Scan(&d, &a, &s, &rev, &revoked) != nil || a != acc || s != sub {
			return 0, false, 0, false
		}
		total++
		if !revoked {
			live++
		}
		if hmac.Equal(d, digest[:]) {
			if rev != initialRevision || orig {
				return 0, false, 0, false
			}
			orig = true
		}
	}
	if rows.Err() != nil {
		return 0, false, 0, false
	}
	return total, orig, live, true
}

// bindingAbsent requires no history at all for either fresh ID.
func bindingAbsent(ctx context.Context, tx *sql.Tx, acc, sub string, digest [32]byte) bool {
	total, _, _, ok := bindingRows(ctx, tx, acc, sub, digest)
	return ok && total == 0
}

// bindingFresh requires exactly the one unrevoked generation-1 row.
func bindingFresh(ctx context.Context, tx *sql.Tx, acc, sub string, digest [32]byte) bool {
	total, orig, live, ok := bindingRows(ctx, tx, acc, sub, digest)
	return ok && total == 1 && live == 1 && orig
}

// bindingReplay requires the original row; newer consistent generations and
// revocation are allowed. It never writes.
func bindingReplay(ctx context.Context, tx *sql.Tx, acc, sub string, digest [32]byte) bool {
	_, orig, _, ok := bindingRows(ctx, tx, acc, sub, digest)
	return ok && orig
}

func insertBinding(ctx context.Context, tx *sql.Tx, acc, sub string, digest [32]byte) bool {
	return execOne(ctx, tx, `INSERT INTO fleet_feed.bearer_credential
(digest, account_id, subscription_id, bearer_revision, revoked) VALUES ($1, $2, $3, $4, false)`,
		digest[:], acc, sub, initialRevision)
}
