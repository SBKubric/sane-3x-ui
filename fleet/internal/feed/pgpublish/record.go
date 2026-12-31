// Package pgpublish writes one already acknowledged publication coordinate into
// fleet_feed.published_projection. It is a trusted internal storage primitive:
// it does not decide who may publish and imports no database driver.
package pgpublish

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

const selectSQL = `SELECT account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref
FROM fleet_feed.published_projection
WHERE account_id = $1 AND subscription_id = $2 AND bearer_revision = $3 AND representation = $4 AND revision = $5`

const insertSQL = `INSERT INTO fleet_feed.published_projection
(account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref)
VALUES ($1, $2, $3, $4, $5, $6, $7)`

// Record stores key and ref, or confirms an identical stored row. It returns
// nil only after a verified, committed exact row. Every failure is exactly
// feed.ErrUntrustedSnapshot; it does not prove that nothing was committed.
func Record(ctx context.Context, db *sql.DB, key handoff.PublicationKey, ref string) error {
	if err := record(ctx, db, key, ref); err != nil {
		return feed.ErrUntrustedSnapshot
	}
	return nil
}

var errFail = errors.New("pgpublish: failed")

func record(ctx context.Context, db *sql.DB, key handoff.PublicationKey, ref string) error {
	if ctx == nil || db == nil || ctx.Err() != nil || !valid(key, ref) {
		return errFail
	}
	conflict, err := write(ctx, db, key, ref)
	if err != nil {
		return errFail
	}
	if conflict {
		return confirm(ctx, db, key, ref)
	}
	return nil
}

// write runs the read-or-insert transaction. conflict is true only when the
// INSERT reported unique violation and the transaction was rolled back.
func write(ctx context.Context, db *sql.DB, key handoff.PublicationKey, ref string) (conflict bool, err error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil || tx == nil {
		return false, errFail
	}
	defer func() { _ = tx.Rollback() }()

	n, err := read(ctx, tx, key, ref)
	if err != nil {
		return false, errFail
	}
	if n == 0 {
		res, err := tx.ExecContext(ctx, insertSQL,
			key.Scope.AccountID, key.Scope.SubscriptionID, key.Scope.BearerRevision,
			key.Scope.Representation, key.Revision, key.ObjectID, ref)
		if err != nil {
			var st interface{ SQLState() string }
			if errors.As(err, &st) && st.SQLState() == "23505" {
				if tx.Rollback() != nil {
					return false, errFail
				}
				return true, nil
			}
			return false, errFail
		}
		if res == nil {
			return false, errFail
		}
		if a, err := res.RowsAffected(); err != nil || a != 1 {
			return false, errFail
		}
		if n, err := read(ctx, tx, key, ref); err != nil || n != 1 {
			return false, errFail
		}
	}
	if ctx.Err() != nil || tx.Commit() != nil || ctx.Err() != nil {
		return false, errFail
	}
	return false, nil
}

// confirm checks, in a new read-only transaction, that the concurrently
// written row is exactly the requested one. It writes nothing.
func confirm(ctx context.Context, db *sql.DB, key handoff.PublicationKey, ref string) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil || tx == nil {
		return errFail
	}
	defer func() { _ = tx.Rollback() }()
	if n, err := read(ctx, tx, key, ref); err != nil || n != 1 {
		return errFail
	}
	if ctx.Err() != nil || tx.Commit() != nil || ctx.Err() != nil {
		return errFail
	}
	return nil
}

// read returns the number of rows (0 or 1) stored for the scope key. A row
// that is not exactly key and ref is an error. The result set is closed.
func read(ctx context.Context, tx *sql.Tx, key handoff.PublicationKey, ref string) (int, error) {
	s := key.Scope
	rows, err := tx.QueryContext(ctx, selectSQL, s.AccountID, s.SubscriptionID, s.BearerRevision, s.Representation, key.Revision)
	if err != nil || rows == nil {
		return 0, errFail
	}
	var account, sub, bearer, repr, rev, objectID, got string
	n := 0
	for rows.Next() {
		n++
		if n > 1 {
			break
		}
		if err := rows.Scan(&account, &sub, &bearer, &repr, &rev, &objectID, &got); err != nil {
			_ = rows.Close()
			return 0, errFail
		}
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if n > 1 || iterErr != nil || closeErr != nil {
		return 0, errFail
	}
	if n == 1 && (account != s.AccountID || sub != s.SubscriptionID || bearer != s.BearerRevision ||
		repr != s.Representation || rev != key.Revision || objectID != key.ObjectID || got != ref) {
		return 0, errFail
	}
	return n, nil
}

func valid(key handoff.PublicationKey, ref string) bool {
	s := key.Scope
	return validUUID(s.AccountID) && validUUID(s.SubscriptionID) && validDecimal(s.BearerRevision) &&
		validText(s.Representation) && validDecimal(key.Revision) && validText(key.ObjectID) && validUUID(ref)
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
