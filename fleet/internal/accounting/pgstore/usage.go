package pgstore

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
)

// UsageBinding is the independently resolved subscription and explicitly
// proven epochs for one opaque, non-secret local credential ID. Resolve
// UnlimitedEpochs independently as a subset of Epochs, only when unlimited
// accounting at the observation is proven. An omitted grant proves nothing.
// Do not infer either proof from the event, grant, or latest owner policy.
type UsageBinding struct {
	Subscription    string
	Epochs          []uint64
	UnlimitedEpochs []uint64
}

// UsageScope is trusted input from the current authenticated assigned REAL
// authority, not a decoded request. The caller must fence changes to the issuer
// and local bindings through completion of ApplyUsage, including replay. An
// expired tranche is not itself a reason to withhold current transport authority.
type UsageScope struct {
	Issuer   accounting.Issuer
	Bindings map[string]UsageBinding // keyed by the exact LocalCredential
}

// ApplyUsage commits a usage batch and returns its stream's highest
// durable contiguous ACK. The caller verifies the CE request, client boundary,
// and trusted sample times; this store checks each finite sample's grant window.
// Do not mutate batch or scope during the call. A canceled or interrupted call
// may have committed; retry the identical batch with freshly resolved authority.
func (s *Store) ApplyUsage(ctx context.Context, scope UsageScope, batch accounting.Batch) (uint64, error) {
	rows, err := usageRows(scope, batch)
	if err != nil {
		return 0, err
	}
	if s == nil || s.db == nil {
		return 0, accounting.ErrUnavailable
	}
	payload, err := json.Marshal(rows)
	if err != nil {
		return 0, accounting.ErrUnavailable
	}
	issuer := scope.Issuer
	var outcome string
	var ack sql.NullInt64
	// Use one parameter for the batch, without interpolating any event bytes.
	// The hex transport also works with the restricted disposable psql fixture.
	err = s.db.QueryRowContext(ctx, `SELECT outcome, ack_seq FROM fleet_accounting.apply_usage(
		$1, $2, $3, $4, $5, $6, pg_catalog.convert_from(pg_catalog.decode($7, 'hex'), 'UTF8')::jsonb)`,
		issuer.Chain, issuer.Node, issuer.Assignment, int64(issuer.Generation), issuer.Incarnation,
		int64(batch.FirstSeq), hex.EncodeToString(payload)).Scan(&outcome, &ack)
	if err != nil {
		return 0, safeError(ctx)
	}
	if outcome == "scope" {
		return 0, accounting.ErrScope
	}
	if err := outcomeError(outcome); err != nil {
		return 0, err
	}
	if !ack.Valid || ack.Int64 < rows[len(rows)-1].Seq {
		return 0, accounting.ErrUnavailable
	}
	return uint64(ack.Int64), nil
}

// Internal SQL arguments, not a CE/wire DTO. The JSON byte slice encodes
// opaque IDs as base64 so PostgreSQL can compare their exact bytes (even NUL).
type usageRow struct {
	Seq          int64  `json:"seq"`
	Subscription string `json:"subscription_id"`
	Local        []byte `json:"local_id"`
	Epoch        int64  `json:"epoch"`
	Grant        string `json:"grant_id,omitempty"`
	Up           int64  `json:"up_bytes"`
	Down         int64  `json:"down_bytes"`
	Observed     int64  `json:"observed_at_ns"`
}

func usageRows(scope UsageScope, batch accounting.Batch) ([]usageRow, error) {
	issuer := scope.Issuer
	if !uuid.MatchString(issuer.Chain) || !uuid.MatchString(issuer.Node) ||
		!uuid.MatchString(issuer.Assignment) || !uuid.MatchString(issuer.Incarnation) {
		return nil, accounting.ErrScope
	}
	if !uuid.MatchString(batch.Incarnation) || batch.FirstSeq == 0 || len(batch.Events) == 0 {
		return nil, accounting.ErrInvalid
	}
	if batch.Incarnation != issuer.Incarnation {
		return nil, accounting.ErrStale
	}
	if !fits(issuer.Generation, batch.FirstSeq) || uint64(len(batch.Events)-1) > math.MaxInt64-batch.FirstSeq {
		return nil, accounting.ErrOverflow
	}
	rows := make([]usageRow, len(batch.Events))
	for i, e := range batch.Events {
		if e.Seq == 0 || !uuid.MatchString(e.Subscription) || e.LocalCredential == "" || !utf8.ValidString(e.LocalCredential) ||
			(e.GrantID != "" && !uuid.MatchString(e.GrantID)) {
			return nil, accounting.ErrInvalid
		}
		if !fits(e.Seq, e.Epoch, e.Up, e.Down) || e.Up > math.MaxInt64-e.Down {
			return nil, accounting.ErrOverflow
		}
		at, err := nanos(e.ObservedAt)
		if err != nil {
			return nil, err
		}
		if e.Seq != batch.FirstSeq+uint64(i) {
			return nil, accounting.ErrConflict
		}
		binding, ok := scope.Bindings[e.LocalCredential]
		if !ok || binding.Subscription != e.Subscription {
			return nil, accounting.ErrScope
		}
		if !slices.Contains(binding.Epochs, e.Epoch) {
			return nil, accounting.ErrStale
		}
		if (e.GrantID == "") != slices.Contains(binding.UnlimitedEpochs, e.Epoch) {
			return nil, accounting.ErrConflict
		}
		rows[i] = usageRow{Seq: int64(e.Seq), Subscription: e.Subscription, Local: []byte(e.LocalCredential),
			Epoch: int64(e.Epoch), Grant: e.GrantID, Up: int64(e.Up), Down: int64(e.Down), Observed: at}
	}
	return rows, nil
}
