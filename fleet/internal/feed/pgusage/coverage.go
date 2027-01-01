package pgusage

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

// Reporter is one expected usage stream and the acknowledged floor required
// of it. The caller supplies it; nothing is discovered from the database.
type Reporter struct {
	Chain, Incarnation, Node, Assignment string
	Generation, MinAck                   uint64
}

// Coverage is the caller's independently fenced statement of the complete
// authoritative stream list for one (Subscription, Epoch) bucket, valid for
// VerifiedAt <= asOf < ValidUntil. It is coverage validation only, not
// liveness, event recency, grant or authentication.
type Coverage struct {
	Subscription           string
	Epoch                  uint64
	VerifiedAt, ValidUntil time.Time
	Reporters              []Reporter
}

type expected struct {
	Chain       string `json:"chain"`
	Incarnation string `json:"incarnation"`
	Node        string `json:"node"`
	Assignment  string `json:"assignment"`
	Generation  int64  `json:"generation"`
	MinAck      int64  `json:"min_ack"`
}

// The single boolean is true only when the snapshot really is REPEATABLE READ
// READ ONLY, every expected cursor exists with the exact identity, generation
// and ack_seq >= min_ack, and no event of this bucket comes from an unlisted
// stream or lies beyond its stream's cursor. Other buckets and extra cursors
// are ignored.
const coverageSQL = `WITH e AS (
  SELECT x.chain, x.incarnation, x.node, x.assignment, x.generation, x.min_ack
  FROM jsonb_to_recordset($3::jsonb) AS x(chain uuid, incarnation uuid, node uuid, assignment uuid, generation bigint, min_ack bigint)
), m AS (
  SELECT e.chain, e.incarnation, c.ack_seq
  FROM e JOIN fleet_accounting.usage_cursor c
    ON c.chain_id = e.chain AND c.agent_incarnation = e.incarnation
   AND c.node_id = e.node AND c.assignment_id = e.assignment
   AND c.assignment_generation = e.generation AND c.ack_seq >= e.min_ack
)
SELECT current_setting('transaction_isolation') = 'repeatable read'
   AND current_setting('transaction_read_only') = 'on'
   AND (SELECT count(*) FROM e) > 0
   AND (SELECT count(*) FROM m) = (SELECT count(*) FROM e)
   AND NOT EXISTS (
     SELECT 1 FROM fleet_accounting.usage_event u
     WHERE u.subscription_id = $1::uuid AND u.epoch = $2::bigint
       AND NOT EXISTS (
         SELECT 1 FROM m
         WHERE m.chain = u.chain_id AND m.incarnation = u.agent_incarnation AND u.seq <= m.ack_seq))`

// ReadCovered validates the caller's coverage against tx, then delegates to
// Read in the same transaction. The caller owns tx (REPEATABLE READ READ ONLY),
// must fence current entitlement, the complete stream list (including retired
// contributors of this bucket) and positive acknowledged floors, and must
// supply a trustworthy asOf and a bounded ValidUntil. Every failure is exactly
// feed.Usage{} and feed.ErrUntrustedSnapshot.
func ReadCovered(ctx context.Context, tx *sql.Tx, c Coverage, asOf time.Time) (feed.Usage, error) {
	if ctx == nil || tx == nil || ctx.Err() != nil {
		return feed.Usage{}, feed.ErrUntrustedSnapshot
	}
	roster, ok := validate(c, asOf)
	if !ok || !covered(ctx, tx, c.Subscription, int64(c.Epoch), roster) || ctx.Err() != nil {
		return feed.Usage{}, feed.ErrUntrustedSnapshot
	}
	return Read(ctx, tx, c.Subscription, c.Epoch, asOf)
}

func validate(c Coverage, asOf time.Time) (string, bool) {
	unix0 := time.Unix(0, 0)
	for _, t := range []time.Time{c.VerifiedAt, c.ValidUntil, asOf} {
		if t.IsZero() || t.Before(unix0) {
			return "", false
		}
	}
	if !validUUID(c.Subscription) || c.Epoch > math.MaxInt64 || asOf.Before(c.VerifiedAt) || !asOf.Before(c.ValidUntil) ||
		len(c.Reporters) == 0 {
		return "", false
	}
	list := make([]expected, 0, len(c.Reporters))
	seen := make(map[[2]string]struct{}, len(c.Reporters))
	for _, r := range c.Reporters {
		if !validUUID(r.Chain) || !validUUID(r.Incarnation) || !validUUID(r.Node) || !validUUID(r.Assignment) ||
			r.Generation > math.MaxInt64 || r.MinAck < 1 || r.MinAck > math.MaxInt64 {
			return "", false
		}
		k := [2]string{r.Chain, r.Incarnation}
		if _, dup := seen[k]; dup {
			return "", false
		}
		seen[k] = struct{}{}
		list = append(list, expected{r.Chain, r.Incarnation, r.Node, r.Assignment, int64(r.Generation), int64(r.MinAck)})
	}
	b, err := json.Marshal(list)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func covered(ctx context.Context, tx *sql.Tx, sub string, epoch int64, roster string) bool {
	rows, err := tx.QueryContext(ctx, coverageSQL, sub, epoch, roster)
	if err != nil || rows == nil {
		return false
	}
	var (
		v  any
		n  int
		ok bool
	)
	for rows.Next() {
		if n++; n > 1 {
			break
		}
		if rows.Scan(&v) != nil {
			n = 2
			break
		}
	}
	iterErr := rows.Err()
	closeErr := rows.Close()
	if n != 1 || iterErr != nil || closeErr != nil {
		return false
	}
	ok, isBool := v.(bool)
	return isBool && ok
}
