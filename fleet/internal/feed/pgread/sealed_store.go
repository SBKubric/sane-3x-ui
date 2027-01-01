package pgread

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

const insertSealedSQL = `INSERT INTO fleet_feed.published_sealed (protected_ref, sealed) VALUES ($1, $2)`

// storedSealedSQL reads only the ciphertext, joining the projection, usage and
// sealed rows on protected_ref with every coordinate bound.
const storedSealedSQL = `SELECT s.sealed
FROM fleet_feed.published_projection p
INNER JOIN fleet_feed.published_usage u ON u.protected_ref = p.protected_ref
INNER JOIN fleet_feed.published_sealed s ON s.protected_ref = p.protected_ref
WHERE p.account_id = $1 AND p.subscription_id = $2 AND p.bearer_revision = $3 AND p.representation = $4
 AND p.revision = $5 AND p.object_id = $6 AND p.protected_ref::text = $7`

// RecordSealed durably pairs one acknowledged publication with its usage
// evidence (exactly as RecordUsage) and, only when that call freshly inserts
// the pair, its sealed object, in one READ COMMITTED transaction. The ref is
// taken only from obj.Ref. Before commit, for a fresh insert and for an exact
// replay alike, the stored ciphertext is reopened through StoredObject and must
// deeply equal obj; the fresh random ciphertext is never compared. Nothing is
// updated or retrofitted: a legacy pair without a sealed row fails. Every
// failure is exactly feed.ErrUntrustedSnapshot with no cause and no logging.
func (c *ObjectCodec) RecordSealed(ctx context.Context, db *sql.DB, p UsageProof, view handoff.OwnerView, obj Protected) (err error) {
	defer func() {
		if recover() != nil || err != nil {
			err = feed.ErrUntrustedSnapshot
		}
	}()
	if c == nil || c.aead == nil || ctx == nil || db == nil || ctx.Err() != nil {
		return fail
	}
	rc := view.Authority.Receipt
	if rc == nil || !sameReceipt(*rc, p.receipt) || p.key != obj.Publication.Key || p.key.ObjectID != view.ObjectID {
		return fail
	}
	if _, ok := encode(p); !ok || !validRoster(p.reporters) {
		return fail
	}
	sealed, err := c.Seal(view, obj)
	if err != nil || len(sealed) <= gcmOverhead || len(sealed) > maxSealedBytes {
		return fail
	}
	ref := obj.Ref
	read := c.StoredObject()
	hook := func(ctx context.Context, tx *sql.Tx, fresh bool) error {
		if fresh {
			res, err := tx.ExecContext(ctx, insertSealedSQL, ref, sealed)
			if n, ok := affected(res, err); !ok || n != 1 {
				return fail
			}
		}
		got, err := read(ctx, tx, p.key, ref)
		if err != nil || !reflect.DeepEqual(got, obj) {
			return fail
		}
		return nil
	}
	return recordUsage(ctx, db, p, ref, hook)
}

// StoredObject is an ObjectReader over the private published_sealed table. It
// queries once, only through the supplied transaction, selecting by every
// publication coordinate and the reference; the reference alone authorizes
// nothing. The result must be exactly one column and one row holding []byte
// (no coercion) within the size bound. It never commits or rolls back.
func (c *ObjectCodec) StoredObject() ObjectReader {
	return c.Reader(storedSealed)
}

func storedSealed(ctx context.Context, tx *sql.Tx, pk handoff.PublicationKey, ref string) ([]byte, error) {
	if ctx == nil || tx == nil {
		return nil, fail
	}
	s := pk.Scope
	rows, err := tx.QueryContext(ctx, storedSealedSQL,
		s.AccountID, s.SubscriptionID, s.BearerRevision, s.Representation, pk.Revision, pk.ObjectID, ref)
	if err != nil || rows == nil {
		return nil, fail
	}
	var (
		out  []byte
		n    int
		bad  bool
		cols []string
	)
	cols, err = rows.Columns()
	if err != nil || len(cols) != 1 {
		bad = true
	}
	for !bad && rows.Next() {
		n++
		var v any
		if n > 1 || rows.Scan(&v) != nil {
			bad = true
			break
		}
		b, ok := v.([]byte)
		if !ok || len(b) <= gcmOverhead || len(b) > maxSealedBytes {
			bad = true
			break
		}
		out = append([]byte(nil), b...)
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if bad || iterErr != nil || closeErr != nil || n != 1 {
		return nil, fail
	}
	return out, nil
}
