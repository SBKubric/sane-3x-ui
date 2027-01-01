// Package catalog creates and reads subscription catalog rows (E02 #300) and seeds
// the E07 ledger in the same transaction. Every request calls the injected
// Authorize callback first; the package has no authorizer, HTTP surface or role
// grants of its own. See README.md.
package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/operations"
)

var (
	ErrDenied              = errors.New("catalog access denied")
	ErrInvalid             = operations.ErrInvalid
	ErrNotFound            = operations.ErrNotFound
	ErrIdempotencyConflict = operations.ErrIdempotencyConflict
	ErrUnavailable         = operations.ErrUnavailable
)

// Scope is the independently trusted principal and catalog target.
type Scope struct{ OwnerID, TargetID string }

type Action string

const (
	CreateSubscription Action = "SUBSCRIPTION_CREATE"
	ReadSubscription   Action = "SUBSCRIPTION_READ"
)

// Authorize owns credentials, RBAC, CSRF, freshness and scope. The third
// argument is empty for creation and the requested subscription ID for lookup.
type Authorize func(context.Context, Action, string) (Scope, error)

// Request is typed input after wire decoding. QuotaBytes "" is unlimited and
// "0" is finite; a nil ExpiresAt never expires.
type Request struct {
	DisplayName, QuotaBytes string
	ExpiresAt               *time.Time
}

// Receipt is stable replay identity only, not current rights.
type Receipt struct{ OperationID, AccountID, SubscriptionID string }

// Snapshot is the current catalog state. It is not authorization for a feed or
// runtime. Active means the account is not retired.
type Snapshot struct {
	Receipt
	DisplayName, QuotaBytes          string
	ExpiresAt                        *time.Time
	AccountRevision, Revision, Epoch int64
	Active, Enabled, Revoked         bool
}

type Store struct {
	db        *sql.DB
	authorize Authorize
}

func New(db *sql.DB, authorize Authorize) *Store { return &Store{db: db, authorize: authorize} }

const kind = "SUBSCRIPTION_CREATE"

var (
	uuidRE  = regexp.MustCompile(`\A[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\z`)
	quotaRE = regexp.MustCompile(`\A(0|[1-9][0-9]*)\z`)
)

const (
	maxExpirySeconds = 253402300799 // 9999-12-31T23:59:59 UTC
	ledgerEpoch      = 1
)

// Create stores a new subscription, or replays the receipt for the same key and
// request in the authorized scope. The bool is true only for a replay. After an
// unknown commit outcome (ErrUnavailable) retry with the same key.
func (s *Store) Create(ctx context.Context, key string, r Request) (Receipt, bool, error) {
	if !s.live(ctx) {
		return Receipt{}, false, ErrUnavailable
	}
	in, err := r.parse()
	if err != nil || !uuidRE.MatchString(key) {
		return Receipt{}, false, ErrInvalid
	}
	scope, err := s.scope(ctx, CreateSubscription, "")
	if err != nil {
		return Receipt{}, false, err
	}
	rc, replayed, err := s.create(ctx, scope, key, in)
	if err != nil {
		return Receipt{}, false, fixed(err)
	}
	return rc, replayed, nil
}

// Get returns the current catalog state for a subscription in the authorized
// scope. Foreign and missing subscriptions are both ErrNotFound.
func (s *Store) Get(ctx context.Context, subscriptionID string) (Snapshot, error) {
	if !s.live(ctx) {
		return Snapshot{}, ErrUnavailable
	}
	return s.lookup(ctx, s.db, subscriptionID)
}

// GetInTx is Get on a caller-owned transaction (intended REPEATABLE READ READ
// ONLY on the authorized DB). A nil tx is ErrUnavailable before authorization;
// otherwise the callback runs exactly once before any SQL, and the pool is
// never queried. The caller keeps the Store and tx private.
func (s *Store) GetInTx(ctx context.Context, tx *sql.Tx, subscriptionID string) (Snapshot, error) {
	if !s.live(ctx) || tx == nil {
		return Snapshot{}, ErrUnavailable
	}
	return s.lookup(ctx, tx, subscriptionID)
}

func (s *Store) lookup(ctx context.Context, q queryer, subscriptionID string) (Snapshot, error) {
	if !uuidRE.MatchString(subscriptionID) {
		return Snapshot{}, ErrInvalid
	}
	scope, err := s.scope(ctx, ReadSubscription, subscriptionID)
	if err != nil {
		return Snapshot{}, err
	}
	w, err := readRow(ctx, q, `o.owner_id = $1 AND o.target_id = $2 AND o.kind = '`+kind+`' AND o.result_subscription_id = $3`,
		scope.OwnerID, scope.TargetID, subscriptionID)
	if errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, ErrNotFound
	}
	if err != nil {
		return Snapshot{}, ErrUnavailable
	}
	snap, err := w.snapshot()
	if err != nil {
		return Snapshot{}, ErrUnavailable
	}
	return snap, nil
}

func (s *Store) live(ctx context.Context) bool {
	return s != nil && s.db != nil && ctx != nil && ctx.Err() == nil
}

// scope calls the callback exactly once and never infers or reuses a scope.
func (s *Store) scope(ctx context.Context, a Action, id string) (Scope, error) {
	if s.authorize == nil {
		return Scope{}, ErrDenied
	}
	sc, err := s.authorize(ctx, a, id)
	if err != nil || !uuidRE.MatchString(sc.OwnerID) || !uuidRE.MatchString(sc.TargetID) {
		return Scope{}, ErrDenied
	}
	if ctx.Err() != nil {
		return Scope{}, ErrUnavailable
	}
	return sc, nil
}

// input is a validated request. quota is nil for unlimited.
type input struct {
	name    string
	quota   *int64
	expires *time.Time // UTC
	hash    operations.RequestHash
	bound   bool     // CreateWithBearer only
	digest  [32]byte // private; never returned or logged
}

func (r Request) parse() (input, error) {
	in := input{name: r.DisplayName}
	if r.DisplayName == "" || !utf8.ValidString(r.DisplayName) || bytes.IndexByte([]byte(r.DisplayName), 0) >= 0 {
		return input{}, ErrInvalid
	}
	if r.QuotaBytes != "" {
		if !quotaRE.MatchString(r.QuotaBytes) {
			return input{}, ErrInvalid
		}
		q, err := strconv.ParseInt(r.QuotaBytes, 10, 64)
		if err != nil {
			return input{}, ErrInvalid
		}
		in.quota = &q
	}
	if r.ExpiresAt != nil {
		u := r.ExpiresAt.UTC()
		if u.Year() < 1970 || u.Year() > 9999 {
			return input{}, ErrInvalid
		}
		in.expires = &u
	}

	// Unambiguous: fixed domain, length-prefixed name, tagged optional fields.
	b := []byte("fleet:catalog:subscription-create:v1\x00")
	b = binary.BigEndian.AppendUint64(b, uint64(len(in.name)))
	b = append(b, in.name...)
	if in.quota == nil {
		b = append(b, 0)
	} else {
		b = binary.BigEndian.AppendUint64(append(b, 1), uint64(*in.quota))
	}
	if in.expires == nil {
		b = append(b, 0)
	} else {
		b = binary.BigEndian.AppendUint64(append(b, 1), uint64(in.expires.Unix()))
		b = binary.BigEndian.AppendUint32(b, uint32(in.expires.Nanosecond()))
	}
	in.hash = operations.Fingerprint(b)
	return in, nil
}

// expiresText is the exact numeric nanosecond text, without int64 overflow.
func (in input) expiresText() any {
	if in.expires == nil {
		return nil
	}
	sec, ns := in.expires.Unix(), in.expires.Nanosecond()
	if sec == 0 {
		return strconv.Itoa(ns)
	}
	return strconv.FormatInt(sec, 10) + leftPad9(ns)
}

func leftPad9(n int) string {
	s := strconv.Itoa(n)
	return "000000000"[len(s):] + s
}

func (in input) quotaArg() any {
	if in.quota == nil {
		return nil
	}
	return *in.quota
}

func (s *Store) create(ctx context.Context, scope Scope, key string, in input) (Receipt, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return Receipt{}, false, ErrUnavailable
	}
	defer func() { _ = tx.Rollback() }() // no-op after commit

	rc, replayed, err := s.createTx(ctx, tx, scope, key, in)
	if err != nil {
		return Receipt{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Receipt{}, false, ErrUnavailable
	}
	return rc, replayed, nil
}

func (s *Store) createTx(ctx context.Context, tx *sql.Tx, scope Scope, key string, in input) (Receipt, bool, error) {
	ids, err := newIDs(3)
	if err != nil {
		return Receipt{}, false, ErrUnavailable
	}
	opID, accID, subID := ids[0], ids[1], ids[2]

	res, err := tx.ExecContext(ctx, `INSERT INTO fleet_core.operation
(id, owner_id, target_id, kind, idempotency_key, request_hash, revision, phase, status, result_subscription_id)
VALUES ($1, $2, $3, '`+kind+`', $4, $5, 1, 'COMMITTED', 'SUCCEEDED', $6)
ON CONFLICT (owner_id, target_id, kind, idempotency_key) DO NOTHING`,
		opID, scope.OwnerID, scope.TargetID, key, in.hash[:], subID)
	if err != nil {
		return Receipt{}, false, ErrUnavailable
	}
	fresh, err := one(res)
	if err != nil {
		return Receipt{}, false, ErrUnavailable
	}

	if !fresh {
		// Existing or suppressed: trust only an independent read of the full key.
		w, err := readRow(ctx, tx, keyWhere, scope.OwnerID, scope.TargetID, key)
		if err != nil {
			return Receipt{}, false, ErrUnavailable
		}
		if !bytes.Equal(w.hash, in.hash[:]) {
			return Receipt{}, false, ErrIdempotencyConflict
		}
		if _, err := w.snapshot(); err != nil || !auditOK(ctx, tx, w.opID, scope.OwnerID) {
			return Receipt{}, false, ErrUnavailable
		}
		if in.bound && !bindingReplay(ctx, tx, w.accID, w.subID, in.digest) {
			return Receipt{}, false, ErrUnavailable
		}
		return w.receipt(), true, nil
	}

	if !execOne(ctx, tx, `INSERT INTO fleet_core.account (id, owner_id, display_name, state, revision)
VALUES ($1, $2, $3, 'ACTIVE', 1)`, accID, scope.OwnerID, in.name) ||
		!execOne(ctx, tx, `INSERT INTO fleet_core.subscription
(id, owner_id, account_id, revision, epoch, quota_bytes, expires_at_ns, enabled, revoked)
VALUES ($1, $2, $3, 1, $4, $5, $6::numeric, true, false)`,
			subID, scope.OwnerID, accID, ledgerEpoch, in.quotaArg(), in.expiresText()) {
		return Receipt{}, false, ErrUnavailable
	}

	// A new ID must have no ledger; never adopt an existing one.
	var exists bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM fleet_accounting.ledger WHERE subscription_id = $1)`, subID).Scan(&exists) != nil || exists {
		return Receipt{}, false, ErrUnavailable
	}
	var seed sql.NullString
	var err2 error
	if in.quota == nil {
		err2 = tx.QueryRowContext(ctx, `SELECT fleet_accounting.open_unlimited_ledger($1::uuid, $2::bigint, 0::bigint)`, subID, ledgerEpoch).Scan(&seed)
	} else {
		err2 = tx.QueryRowContext(ctx, `SELECT fleet_accounting.open_ledger($1::uuid, $2::bigint, $3::bigint, 0::bigint)`, subID, ledgerEpoch, *in.quota).Scan(&seed)
	}
	if err2 != nil || !seed.Valid || seed.String != "ok" {
		return Receipt{}, false, ErrUnavailable
	}
	if in.bound && (!bindingAbsent(ctx, tx, accID, subID, in.digest) || !insertBinding(ctx, tx, accID, subID, in.digest)) {
		return Receipt{}, false, ErrUnavailable
	}
	if _, err := tx.ExecContext(ctx, `SELECT fleet_core.record_operation_event($1::uuid, 1::bigint, $2::uuid, 'COMMITTED', 'SUCCEEDED')`,
		opID, scope.OwnerID); err != nil {
		return Receipt{}, false, ErrUnavailable
	}

	// Recheck every effect and the exact input before commit.
	w, err := readRow(ctx, tx, keyWhere, scope.OwnerID, scope.TargetID, key)
	if err != nil {
		return Receipt{}, false, ErrUnavailable
	}
	snap, err := w.snapshot()
	if err != nil || !auditOK(ctx, tx, opID, scope.OwnerID) || !w.fresh(in, opID, accID, subID) ||
		snap.DisplayName != in.name || snap.AccountRevision != 1 || snap.Revision != 1 || snap.Epoch != ledgerEpoch ||
		!snap.Active || !snap.Enabled || snap.Revoked {
		return Receipt{}, false, ErrUnavailable
	}
	if in.bound && !bindingFresh(ctx, tx, accID, subID, in.digest) {
		return Receipt{}, false, ErrUnavailable
	}
	return w.receipt(), false, nil
}

const keyWhere = `o.owner_id = $1 AND o.target_id = $2 AND o.kind = '` + kind + `' AND o.idempotency_key = $3`

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// row is one operation->subscription->account join plus the E07 ledger, which
// is nullable so an absent ledger is reported as inconsistent rather than missing.
type row struct {
	opID, phase, status, subID, accID, name, state string
	hash                                           []byte
	opRev, subRev, epoch, accRev                   int64
	quota, lEpoch, lQuota, spent, held, quar       sql.NullInt64
	expires                                        sql.NullString
	enabled, revoked                               bool
}

func readRow(ctx context.Context, q queryer, where string, args ...any) (row, error) {
	var w row
	err := q.QueryRowContext(ctx, `SELECT o.id, o.request_hash, o.revision, o.phase, o.status,
 s.id, s.account_id, s.revision, s.epoch, s.quota_bytes, s.expires_at_ns::text, s.enabled, s.revoked,
 a.display_name, a.state, a.revision,
 l.epoch, l.quota, l.spent, l.reserved, l.quarantined
FROM fleet_core.operation o
JOIN fleet_core.subscription s ON s.owner_id = o.owner_id AND s.id = o.result_subscription_id
JOIN fleet_core.account a ON a.owner_id = s.owner_id AND a.id = s.account_id
LEFT JOIN fleet_accounting.ledger l ON l.subscription_id = s.id
WHERE `+where, args...).Scan(&w.opID, &w.hash, &w.opRev, &w.phase, &w.status,
		&w.subID, &w.accID, &w.subRev, &w.epoch, &w.quota, &w.expires, &w.enabled, &w.revoked,
		&w.name, &w.state, &w.accRev,
		&w.lEpoch, &w.lQuota, &w.spent, &w.held, &w.quar)
	return w, err
}

func (w row) receipt() Receipt { return Receipt{w.opID, w.accID, w.subID} }

// snapshot validates the row against the E07 ledger and projects it.
func (w row) snapshot() (Snapshot, error) {
	bad := errors.New("inconsistent")
	if w.opRev != 1 || w.phase != "COMMITTED" || w.status != "SUCCEEDED" || w.subRev < 1 || w.accRev < 1 || w.epoch < 0 ||
		(w.state != "ACTIVE" && w.state != "RETIRED") || w.name == "" {
		return Snapshot{}, bad
	}
	// Ledger: same epoch and same mode/quota; spent is never copied.
	if !w.lEpoch.Valid || !w.spent.Valid || !w.held.Valid || !w.quar.Valid || w.lEpoch.Int64 != w.epoch ||
		w.lQuota.Valid != w.quota.Valid || (w.quota.Valid && w.lQuota.Int64 != w.quota.Int64) ||
		(!w.quota.Valid && (w.held.Int64 != 0 || w.quar.Int64 != 0)) {
		return Snapshot{}, bad
	}
	snap := Snapshot{
		Receipt:         w.receipt(),
		DisplayName:     w.name,
		AccountRevision: w.accRev, Revision: w.subRev, Epoch: w.epoch,
		Active: w.state == "ACTIVE", Enabled: w.enabled, Revoked: w.revoked,
	}
	if w.quota.Valid {
		snap.QuotaBytes = strconv.FormatInt(w.quota.Int64, 10)
	}
	if w.expires.Valid {
		t, ok := parseNanos(w.expires.String)
		if !ok {
			return Snapshot{}, bad
		}
		snap.ExpiresAt = &t
	}
	return snap, nil
}

// fresh reports whether the row is exactly the new baseline for this input.
func (w row) fresh(in input, opID, accID, subID string) bool {
	if w.opID != opID || w.accID != accID || w.subID != subID || !bytes.Equal(w.hash, in.hash[:]) ||
		w.name != in.name || w.state != "ACTIVE" || w.accRev != 1 || w.subRev != 1 || w.epoch != ledgerEpoch ||
		!w.enabled || w.revoked || w.spent.Int64 != 0 || w.held.Int64 != 0 || w.quar.Int64 != 0 {
		return false
	}
	if w.quota.Valid != (in.quota != nil) || (in.quota != nil && w.quota.Int64 != *in.quota) {
		return false
	}
	if w.expires.Valid != (in.expires != nil) {
		return false
	}
	if in.expires != nil {
		t, ok := parseNanos(w.expires.String)
		return ok && t.Equal(*in.expires)
	}
	return true
}

var nanosRE = regexp.MustCompile(`\A(0|[1-9][0-9]*)\z`)

func parseNanos(n string) (time.Time, bool) {
	if !nanosRE.MatchString(n) || len(n) > 21 {
		return time.Time{}, false
	}
	secs, frac := "0", n
	if len(n) > 9 {
		secs, frac = n[:len(n)-9], n[len(n)-9:]
	}
	sec, err1 := strconv.ParseInt(secs, 10, 64)
	ns, err2 := strconv.ParseInt(frac, 10, 64)
	if err1 != nil || err2 != nil || sec > maxExpirySeconds {
		return time.Time{}, false
	}
	return time.Unix(sec, ns).UTC(), true
}

// auditOK requires exactly one audit event and one outbox row, by the owner.
func auditOK(ctx context.Context, q queryer, opID, owner string) bool {
	var all, match, outAll, outMatch int
	err := q.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM fleet_core.audit a WHERE a.operation_id = $1),
 (SELECT count(*) FROM fleet_core.audit a WHERE a.operation_id = $1 AND a.revision = 1 AND a.actor_id = $2
   AND a.phase = 'COMMITTED' AND a.status = 'SUCCEEDED'),
 (SELECT count(*) FROM fleet_core.outbox b WHERE b.operation_id = $1),
 (SELECT count(*) FROM fleet_core.outbox b WHERE b.operation_id = $1 AND b.revision = 1)`,
		opID, owner).Scan(&all, &match, &outAll, &outMatch)
	return err == nil && all == 1 && match == 1 && outAll == 1 && outMatch == 1
}

func one(res sql.Result) (bool, error) {
	n, err := res.RowsAffected()
	if err != nil || n < 0 || n > 1 {
		return false, ErrUnavailable
	}
	return n == 1, nil
}

func execOne(ctx context.Context, tx *sql.Tx, query string, args ...any) bool {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false
	}
	ok, err := one(res)
	return err == nil && ok
}

// fixed maps any internal failure to a fixed sentinel; driver errors never leak.
func fixed(err error) error {
	switch {
	case errors.Is(err, ErrIdempotencyConflict):
		return ErrIdempotencyConflict
	case errors.Is(err, ErrInvalid):
		return ErrInvalid
	case errors.Is(err, ErrDenied):
		return ErrDenied
	default:
		return ErrUnavailable
	}
}

// newIDs returns n distinct random version 4 UUIDs.
func newIDs(n int) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, n)
	for len(out) < n {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		b[6] = b[6]&0x0f | 0x40
		b[8] = b[8]&0x3f | 0x80
		h := hex.EncodeToString(b[:])
		id := h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}
