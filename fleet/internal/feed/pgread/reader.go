// Package pgread loads one request's handoff.Records from a single read-only
// PostgreSQL transaction: the E08 publication lookup row plus two trusted
// callbacks (current owner authority, protected object provenance) that run
// inside that same transaction. The separate RecordUsage writer stores a
// confirmed publication pair atomically. This package opens no listener,
// keeps no state between requests and imports no database driver.
package pgread

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

// OwnerReader independently reads the current owner authority for the
// authenticated key. It must use only the supplied transaction, never commit or
// roll it back, and return stable owned values.
type OwnerReader func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, error)

// Protected is the stored protected object as actually read: its opaque
// reference, its acknowledged publication (with the key from the stored
// record, not an echo of the lookup), prepared fragments and fragment bindings
// the same transaction confirmed absent.
type Protected struct {
	Ref         string
	Publication handoff.Publication
	Fragments   []handoff.Fragment
	Missing     []handoff.FragmentKey
}

// ObjectReader loads the protected object once. It receives the expected key
// and the opaque protected reference; neither is proof. It must use only the
// supplied transaction, never commit it, return stable owned values and
// independently verify provenance.
type ObjectReader func(context.Context, *sql.Tx, handoff.PublicationKey, string) (Protected, error)

const query = `SELECT account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref
FROM fleet_feed.published_projection
WHERE account_id = $1 AND subscription_id = $2 AND bearer_revision = $3 AND representation = $4 AND revision = $5`

// New returns a handoff.LoadRecords. Every failure yields zero Records and
// exactly feed.ErrUntrustedSnapshot; records are returned only after the
// transaction committed.
func New(db *sql.DB, owner OwnerReader, object ObjectReader) handoff.LoadRecords {
	return func(ctx context.Context, key delivery.ReadKey) (handoff.Records, error) {
		r, err := load(ctx, db, owner, object, key)
		if err != nil {
			return handoff.Records{}, feed.ErrUntrustedSnapshot
		}
		return r, nil
	}
}

type errFail struct{}

func (errFail) Error() string { return "pgread: failed" }

var fail error = errFail{}

func load(ctx context.Context, db *sql.DB, owner OwnerReader, object ObjectReader, key delivery.ReadKey) (handoff.Records, error) {
	if db == nil || owner == nil || object == nil || ctx == nil || ctx.Err() != nil || !validScope(key) {
		return handoff.Records{}, fail
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil || tx == nil {
		return handoff.Records{}, fail
	}
	defer func() { _ = tx.Rollback() }()

	view, err := owner(ctx, tx, key)
	if err != nil {
		return handoff.Records{}, fail
	}
	rc := view.Authority.Receipt
	if rc == nil || !validText(view.ObjectID) ||
		rc.AccountID != key.AccountID || rc.SubscriptionID != key.SubscriptionID ||
		rc.BearerRevision != key.BearerRevision || rc.Representation != key.Representation ||
		!validDecimal(rc.Revision) {
		return handoff.Records{}, fail
	}
	pk := handoff.PublicationKey{Scope: key, Revision: rc.Revision, ObjectID: view.ObjectID}

	ref, err := lookup(ctx, tx, pk)
	if err != nil {
		return handoff.Records{}, fail
	}
	if ctx.Err() != nil {
		return handoff.Records{}, fail
	}

	obj, err := object(ctx, tx, pk, ref)
	if err != nil || !validUUID(obj.Ref) || obj.Ref != ref || obj.Publication.Key != pk {
		return handoff.Records{}, fail
	}
	rec := handoff.Records{
		Scope:       key,
		Owner:       view,
		Publication: obj.Publication,
		Fragments:   slices.Clone(obj.Fragments),
		Missing:     slices.Clone(obj.Missing),
	}
	if _, err := handoff.NewReadSet(rec); err != nil {
		return handoff.Records{}, fail
	}
	if ctx.Err() != nil {
		return handoff.Records{}, fail
	}
	if err := tx.Commit(); err != nil {
		return handoff.Records{}, fail
	}
	if ctx.Err() != nil {
		return handoff.Records{}, fail
	}
	return rec, nil
}

// lookup reads exactly one E08 row for the exact key and returns its verified
// protected_ref. The result set is closed before it returns.
func lookup(ctx context.Context, tx *sql.Tx, pk handoff.PublicationKey) (string, error) {
	rows, err := tx.QueryContext(ctx, query,
		pk.Scope.AccountID, pk.Scope.SubscriptionID, pk.Scope.BearerRevision, pk.Scope.Representation, pk.Revision)
	if err != nil || rows == nil {
		return "", fail
	}
	var account, sub, bearer, repr, rev, objectID, ref string
	n := 0
	for rows.Next() {
		n++
		if n > 1 {
			break
		}
		if err := rows.Scan(&account, &sub, &bearer, &repr, &rev, &objectID, &ref); err != nil {
			_ = rows.Close()
			return "", fail
		}
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if n != 1 || iterErr != nil || closeErr != nil {
		return "", fail
	}
	if !validUUID(account) || !validUUID(sub) || !validDecimal(bearer) || !validText(repr) ||
		!validDecimal(rev) || !validText(objectID) || !validUUID(ref) {
		return "", fail
	}
	if account != pk.Scope.AccountID || sub != pk.Scope.SubscriptionID || bearer != pk.Scope.BearerRevision ||
		repr != pk.Scope.Representation || rev != pk.Revision || objectID != pk.ObjectID {
		return "", fail
	}
	return ref, nil
}

func validScope(k delivery.ReadKey) bool {
	return validUUID(k.AccountID) && validUUID(k.SubscriptionID) &&
		validDecimal(k.BearerRevision) && validText(k.Representation)
}

// validText: nonblank, valid UTF-8, no NUL. Compared exactly, never trimmed.
func validText(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// validDecimal: canonical unsigned decimal string (0 or no leading zero).
func validDecimal(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// validUUID: canonical lowercase, version 1-8, RFC variant (so never Nil/Max).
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
