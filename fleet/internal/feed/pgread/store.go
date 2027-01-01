package pgread

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// maxUnixSec is 9999-12-31T23:59:59 UTC, the upper bound of migration 0301's
// as_of_ns, valid_until_ns and expires_at_ns (253402300799999999999 ns).
const maxUnixSec = 253402300799

const insertProjectionSQL = `INSERT INTO fleet_feed.published_projection
(account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT DO NOTHING`

// Text parameters are cast through text so no driver-specific numeric or jsonb
// encoding is needed and nothing is rounded on input.
const insertUsageSQL = `INSERT INTO fleet_feed.published_usage
(protected_ref, epoch, authority_watermark, quota_bytes, pending_duration_ms,
 as_of_ns, valid_until_ns, expires_at_ns, up_bytes, down_bytes, observed_at_ns, reporters)
VALUES ($1, $2, $3, $4::text, $5::text, $6::text::numeric, $7::text::numeric, $8::text::numeric,
 $9, $10, $11, $12::text::jsonb)`

// fetchSQL joins the projection to its usage through protected_ref, filtered by
// the full publication key and object_id (and the reference when given), and
// projects one row per original reporter. Bounded bigint casts are guarded by
// strict integral equality; the schema also guarantees them.
const fetchSQL = `SELECT p.protected_ref::text, u.epoch, u.authority_watermark, u.quota_bytes, u.pending_duration_ms,
 trunc(u.as_of_ns)::text, trunc(u.valid_until_ns)::text, trunc(u.expires_at_ns)::text,
 u.up_bytes, u.down_bytes, u.observed_at_ns,
 r.chain, r.incarnation, r.node, r.assignment,
 CASE WHEN r.generation = trunc(r.generation) AND r.generation >= 0 AND r.generation <= 9223372036854775807
  THEN r.generation::bigint END,
 CASE WHEN r.min_ack = trunc(r.min_ack) AND r.min_ack >= 1 AND r.min_ack <= 9223372036854775807
  THEN r.min_ack::bigint END
FROM fleet_feed.published_projection p
INNER JOIN fleet_feed.published_usage u ON u.protected_ref = p.protected_ref
CROSS JOIN LATERAL jsonb_to_recordset(u.reporters)
 AS r(chain text, incarnation text, node text, assignment text, generation numeric, min_ack numeric)
WHERE p.account_id = $1 AND p.subscription_id = $2 AND p.bearer_revision = $3 AND p.representation = $4
 AND p.revision = $5 AND p.object_id = $6 AND ($7::text IS NULL OR p.protected_ref::text = $7::text)`

// RecordUsage durably pairs one acknowledged publication coordinate with its
// confirmed usage evidence in a single READ COMMITTED transaction. p must come
// from ConfirmUsage and ref is the independent protected reference from the
// trusted publisher after acknowledgement. Only the call that inserts the
// projection may insert usage; any existing pair is verified exactly and never
// overwritten or retrofitted. It grants nothing and never looks up "latest".
// Every failure, including an ambiguous commit, is exactly
// feed.ErrUntrustedSnapshot with no cause and no logging.
func RecordUsage(ctx context.Context, db *sql.DB, p UsageProof, ref string) error {
	if recordUsage(ctx, db, p, ref, nil) != nil {
		return feed.ErrUntrustedSnapshot
	}
	return nil
}

// postFetch runs in the recording transaction after the pair was inserted (when
// fresh) and cross-checked, immediately before commit. It must not commit or
// roll back; any error rolls the whole transaction back.
type postFetch func(ctx context.Context, tx *sql.Tx, fresh bool) error

func recordUsage(ctx context.Context, db *sql.DB, p UsageProof, ref string, hook postFetch) error {
	if ctx == nil || db == nil || ctx.Err() != nil || !validUUID(ref) {
		return fail
	}
	want, ok := encode(p)
	if !ok || !validRoster(p.reporters) {
		return fail
	}
	roster, err := json.Marshal(wireRoster(p.reporters))
	if err != nil {
		return fail
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil || tx == nil {
		return fail
	}
	defer func() { _ = tx.Rollback() }()

	s := p.key.Scope
	res, err := tx.ExecContext(ctx, insertProjectionSQL,
		s.AccountID, s.SubscriptionID, s.BearerRevision, s.Representation, p.key.Revision, p.key.ObjectID, ref)
	n, ok := affected(res, err)
	if !ok || n > 1 {
		return fail
	}
	fresh := n == 1
	if n == 1 { // only the inserter of the projection may write usage
		res, err = tx.ExecContext(ctx, insertUsageSQL, ref, want.epoch, want.watermark,
			want.quota.arg(), want.pending.arg(), want.asOf, want.validUntil, want.expires.arg(),
			want.up, want.down, want.observed, string(roster))
		if n, ok := affected(res, err); !ok || n != 1 {
			return fail
		}
	}
	got, stored, err := fetch(ctx, tx, p.key, ref)
	if err != nil || got.ref != ref || got.row != want || !sameRoster(p.reporters, stored) {
		return fail
	}
	if hook != nil && hook(ctx, tx, fresh) != nil {
		return fail
	}
	if ctx.Err() != nil || tx.Commit() != nil || ctx.Err() != nil {
		return fail
	}
	return nil
}

func affected(res sql.Result, err error) (int64, bool) {
	if err != nil || res == nil {
		return 0, false
	}
	n, err := res.RowsAffected()
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// CurrentOwner independently resolves, exactly once and only through the given
// transaction, the current owner view (receipt, object, entitlement) and the
// fenced coverage. Nothing in it is taken from the request.
type CurrentOwner func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error)

// StoredOwner is CoveredOwner whose proof is the persisted one. The current
// source is resolved once; the stored row for the exact publication key and
// object must equal the independent receipt and coverage epoch, and only then
// is it given to CoveredOwner. No cached or in-memory proof and no fallback
// exist, the transaction is never owned, and every failure is zero and
// feed.ErrUntrustedSnapshot.
func StoredOwner(source CurrentOwner, now func() time.Time) OwnerReader {
	return CoveredOwner(func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, UsageProof, pgusage.Coverage, error) {
		if ctx == nil || tx == nil || source == nil {
			return handoff.OwnerView{}, UsageProof{}, pgusage.Coverage{}, fail
		}
		view, cov, err := source(ctx, tx, key)
		if err != nil {
			return handoff.OwnerView{}, UsageProof{}, pgusage.Coverage{}, fail
		}
		p, ok := storedProof(ctx, tx, key, view, cov)
		if !ok {
			return handoff.OwnerView{}, UsageProof{}, pgusage.Coverage{}, fail
		}
		ent, ok := quotaGuard(ctx, tx, p, view.Authority.Entitlement)
		if !ok {
			return handoff.OwnerView{}, UsageProof{}, pgusage.Coverage{}, fail
		}
		view.Authority.Entitlement = ent
		return view, p, cov, nil
	}, now)
}

func storedProof(ctx context.Context, tx *sql.Tx, key delivery.ReadKey, view handoff.OwnerView, cov pgusage.Coverage) (UsageProof, bool) {
	rc := view.Authority.Receipt
	if rc == nil || !validText(view.ObjectID) || !validDecimal(rc.Revision) || cov.Epoch > math.MaxInt64 {
		return UsageProof{}, false
	}
	p := UsageProof{ok: true, key: handoff.PublicationKey{Scope: key, Revision: rc.Revision, ObjectID: view.ObjectID},
		receipt: cloneReceipt(*rc), epoch: cov.Epoch}
	want, ok := encode(p)
	if !ok {
		return UsageProof{}, false
	}
	got, stored, err := fetch(ctx, tx, p.key, nil)
	if err != nil || got.row != want || !validRoster(stored) {
		return UsageProof{}, false
	}
	p.reporters = stored
	return p, true
}

// nstr is a nullable text column in comparable form.
type nstr struct {
	v  string
	ok bool
}

func (n nstr) arg() any {
	if !n.ok {
		return nil
	}
	return n.v
}

// row is the exact stored scalar form of a proof (everything but the roster).
type row struct {
	epoch                   int64
	watermark               string
	quota, pending, expires nstr
	asOf, validUntil        string
	up, down, observed      int64
}

type stored struct {
	ref string
	row row
}

// encode validates the proof's key, receipt and usage against every constraint
// of migration 0301 and returns its exact stored form.
func encode(p UsageProof) (row, bool) {
	k, r := p.key, p.receipt
	s := k.Scope
	if !p.ok || !validScope(s) || !validDecimal(k.Revision) || !validText(k.ObjectID) || p.epoch > math.MaxInt64 ||
		r.AccountID != s.AccountID || r.SubscriptionID != s.SubscriptionID || r.BearerRevision != s.BearerRevision ||
		r.Representation != s.Representation || r.Revision != k.Revision || !validDecimal(r.AuthorityWatermark) {
		return row{}, false
	}
	asOf, ok1 := nsText(r.AsOf)
	until, ok2 := nsText(r.ValidUntil)
	if !ok1 || !ok2 || !r.AsOf.Before(r.ValidUntil) {
		return row{}, false
	}
	out := row{epoch: int64(p.epoch), watermark: r.AuthorityWatermark, asOf: asOf, validUntil: until}
	h := r.Header
	var ok bool
	if out.quota, ok = positive(h.QuotaBytes); !ok {
		return row{}, false
	}
	if out.pending, ok = positive(h.PendingDurationMs); !ok || (out.pending.ok && h.ExpiresAt != nil) {
		return row{}, false
	}
	if h.ExpiresAt != nil {
		t, ok := nsText(*h.ExpiresAt)
		if !ok || !h.ExpiresAt.After(r.AsOf) {
			return row{}, false
		}
		out.expires = nstr{t, true}
	}
	u := h.Usage
	up, okU := int64Decimal(u.UpBytes)
	down, okD := int64Decimal(u.DownBytes)
	obs, okO := nsText(u.ObservedAt)
	if !numeric(u) || !okU || !okD || !okO || up > math.MaxInt64-down || u.ObservedAt.After(r.AsOf) {
		return row{}, false
	}
	o, err := strconv.ParseInt(obs, 10, 64) // beyond int64 nanoseconds is unsupported
	if err != nil {
		return row{}, false
	}
	out.up, out.down, out.observed = up, down, o
	return out, true
}

// positive maps "" to NULL and a canonical decimal >= 1 to itself.
func positive(s string) (nstr, bool) {
	if s == "" {
		return nstr{}, true
	}
	if !validDecimal(s) || s == "0" {
		return nstr{}, false
	}
	return nstr{s, true}, true
}

func int64Decimal(s string) (int64, bool) {
	if !validDecimal(s) {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// nsText is the exact whole-nanosecond count since the Unix epoch as a decimal,
// without UnixNano overflow, rounding or floats. Only 1970..9999 UTC is valid.
func nsText(t time.Time) (string, bool) {
	sec := t.Unix()
	if sec < 0 || sec > maxUnixSec {
		return "", false
	}
	ns := strconv.Itoa(t.Nanosecond())
	if sec == 0 {
		return ns, true
	}
	return strconv.FormatInt(sec, 10) + strings.Repeat("0", 9-len(ns)) + ns, true
}

func validRoster(rs []pgusage.Reporter) bool {
	if len(rs) == 0 {
		return false
	}
	seen := make(map[[2]string]struct{}, len(rs))
	for _, r := range rs {
		if !validUUID(r.Chain) || !validUUID(r.Incarnation) || !validUUID(r.Node) || !validUUID(r.Assignment) ||
			r.Generation > math.MaxInt64 || r.MinAck < 1 || r.MinAck > math.MaxInt64 {
			return false
		}
		k := [2]string{r.Chain, r.Incarnation}
		if _, dup := seen[k]; dup {
			return false
		}
		seen[k] = struct{}{}
	}
	return true
}

// sameRoster is exact set equality (identity, node, assignment, generation and
// MinAck) ignoring order.
func sameRoster(a, b []pgusage.Reporter) bool {
	if len(a) != len(b) {
		return false
	}
	m := make(map[[2]string]pgusage.Reporter, len(a))
	for _, r := range a {
		m[[2]string{r.Chain, r.Incarnation}] = r
	}
	for _, r := range b {
		k := [2]string{r.Chain, r.Incarnation}
		o, ok := m[k]
		if !ok || o != r {
			return false
		}
		delete(m, k)
	}
	return len(m) == 0
}

// wireReporter is the exact stored key spelling; pgusage.Reporter is never
// marshaled directly.
type wireReporter struct {
	Chain       string `json:"chain"`
	Incarnation string `json:"incarnation"`
	Node        string `json:"node"`
	Assignment  string `json:"assignment"`
	Generation  int64  `json:"generation"`
	MinAck      int64  `json:"min_ack"`
}

func wireRoster(rs []pgusage.Reporter) []wireReporter {
	out := make([]wireReporter, len(rs))
	for i, r := range rs {
		out[i] = wireReporter{r.Chain, r.Incarnation, r.Node, r.Assignment, int64(r.Generation), int64(r.MinAck)}
	}
	return out
}

// fetch reads the joined row(s) for the exact key and object (and ref when it
// is a string) in tx. Every roster entry is one row; all rows must agree on
// the scalar columns. Zero rows, malformed values, duplicate streams and
// iteration or close errors fail. The result set is closed before return.
func fetch(ctx context.Context, tx *sql.Tx, k handoff.PublicationKey, ref any) (stored, []pgusage.Reporter, error) {
	s := k.Scope
	rows, err := tx.QueryContext(ctx, fetchSQL,
		s.AccountID, s.SubscriptionID, s.BearerRevision, s.Representation, k.Revision, k.ObjectID, ref)
	if err != nil || rows == nil {
		return stored{}, nil, fail
	}
	var (
		first   stored
		roster  []pgusage.Reporter
		bad     bool
		seen    = map[[2]string]struct{}{}
		refText string
	)
	for rows.Next() {
		var (
			cur                     stored
			quota, pending, expires sql.NullString
			chain, inc, node, asg   string
			gen, ack                sql.NullInt64
		)
		if rows.Scan(&refText, &cur.row.epoch, &cur.row.watermark, &quota, &pending,
			&cur.row.asOf, &cur.row.validUntil, &expires, &cur.row.up, &cur.row.down, &cur.row.observed,
			&chain, &inc, &node, &asg, &gen, &ack) != nil || !gen.Valid || !ack.Valid || gen.Int64 < 0 || ack.Int64 < 1 {
			bad = true
			break
		}
		cur.ref = refText
		cur.row.quota = nstr{quota.String, quota.Valid}
		cur.row.pending = nstr{pending.String, pending.Valid}
		cur.row.expires = nstr{expires.String, expires.Valid}
		if len(roster) == 0 {
			first = cur
		} else if cur != first {
			bad = true
			break
		}
		r := pgusage.Reporter{Chain: chain, Incarnation: inc, Node: node, Assignment: asg,
			Generation: uint64(gen.Int64), MinAck: uint64(ack.Int64)}
		id := [2]string{chain, inc}
		if _, dup := seen[id]; dup {
			bad = true
			break
		}
		seen[id] = struct{}{}
		roster = append(roster, r)
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if bad || iterErr != nil || closeErr != nil || len(roster) == 0 || !validUUID(first.ref) {
		return stored{}, nil, fail
	}
	return first, roster, nil
}
