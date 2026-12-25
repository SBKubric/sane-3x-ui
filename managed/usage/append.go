package usage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

// Event is the CE UsageEvent projection: no source ID, authority, grant
// receipt, or reader identity is put on the wire.
type Event struct {
	Seq          uint64    `json:"seq,string"`
	Subscription string    `json:"subscriptionId"`
	LocalBinding string    `json:"localCredentialId"`
	Epoch        uint64    `json:"quotaEpoch,string"`
	GrantID      string    `json:"grantId,omitempty"`
	Up           uint64    `json:"upBytes,string"`
	Down         uint64    `json:"downBytes,string"`
	ObservedAt   time.Time `json:"observedAt"`
}

// Append atomically records one independently attributed observation, its
// sequence and any finite debit. An exact retry returns its original sequence
// (including after ACK); a conflicting retry changes nothing. Any error means
// do not advance the source; retry the identical observation if appropriate.
func (s *Store) Append(ctx context.Context, r Reader, d Delta, b Binding) (uint64, error) {
	if !r.valid() {
		return 0, ErrInvalid
	}
	var seq uint64
	err := s.write(ctx, func(tx *sql.Tx) error {
		i := r.Issuer
		c, err := current(ctx, tx, i)
		if err != nil {
			return err
		}
		if c.reader.ID != r.ID {
			return ErrScope
		}
		observed := d.ObservedAt.UTC()
		if err := validateDelta(i, d, b, observed); err != nil {
			return err
		}
		e := Event{Subscription: d.Subscription, LocalBinding: d.LocalBinding, Epoch: d.Epoch,
			GrantID: d.GrantID, Up: d.Up, Down: d.Down, ObservedAt: observed}
		var debit grantDebit
		if b.Grant != nil {
			debit, err = loadDebit(ctx, tx, i, *b.Grant)
			if err != nil {
				return err
			}
		}
		p, err := scanEvent(tx.QueryRowContext(ctx, `SELECT `+eventFields+` FROM managed_usage_outbox
      WHERE chain = ? AND incarnation = ? AND source_id = ?`, i.Chain, i.Incarnation, d.SourceID))
		if err == nil {
			e.Seq = p.Seq
			if e != p {
				return ErrConflict
			}
			seq = p.Seq
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if c.last == math.MaxUint64 {
			return ErrOverflow
		}
		if b.Grant != nil {
			amount := e.Up + e.Down // checked before any arithmetic or write
			if amount > b.Grant.Amount-debit.used {
				return ErrConflict
			}
			debit.used += amount
		}
		e.Seq = uint64(c.last) + 1
		if err := insertEvent(ctx, tx, i, d.SourceID, e, debit); err != nil {
			return err
		}
		if err := oneRow(tx.ExecContext(ctx, `UPDATE managed_usage_cursor SET last_seq = ?
      WHERE chain = ? AND incarnation = ?`, dbUint(e.Seq).bytes(), i.Chain, i.Incarnation)); err != nil {
			return err
		}
		seq = e.Seq
		return nil
	})
	if err != nil {
		return 0, err
	}
	return seq, nil
}

func validateDelta(i Issuer, d Delta, b Binding, observed time.Time) error {
	if !b.Issuer.valid() || !validID(d.SourceID) || !validID(d.LocalBinding) || !validID(b.LocalBinding) ||
		!validUUID(d.Subscription) || !validUUID(b.Subscription) || !validOptionalUUID(d.GrantID) || !validTime(observed) {
		return ErrInvalid
	}
	if g := b.Grant; g != nil && (!g.Issuer.valid() || !validUUID(g.Subscription) || !validUUID(g.ID)) {
		return ErrInvalid
	}
	if math.MaxUint64-d.Up < d.Down {
		return ErrOverflow
	}
	if err := matchIssuer(i, b.Issuer); err != nil {
		return err
	}
	if b.Subscription != d.Subscription || b.LocalBinding != d.LocalBinding {
		return ErrScope
	}
	if b.Epoch != d.Epoch {
		return ErrStale
	}
	switch b.Mode {
	case Unlimited:
		if b.Grant != nil || d.GrantID != "" {
			return ErrConflict
		}
	case Finite:
		g := b.Grant
		if g == nil || g.ID != d.GrantID {
			return ErrConflict
		}
		if err := matchIssuer(i, g.Issuer); err != nil {
			return err
		}
		if g.Subscription != d.Subscription {
			return ErrScope
		}
		if g.Epoch != d.Epoch {
			return ErrStale
		}
		if g.Amount == 0 || !validTime(g.NotBefore.UTC()) || !validTime(g.NotAfter.UTC()) || !g.NotBefore.Before(g.NotAfter) {
			return ErrInvalid
		}
		if observed.Before(g.NotBefore) || !observed.Before(g.NotAfter) {
			return ErrConflict
		}
	default:
		return ErrInvalid
	}
	return nil
}

// Each finite row is a checkpoint of the grant's immutable receipt and total
// observed use. Indexed lookup of the latest row also survives logical ACK.
type grantDebit struct {
	amount, used uint64
	start, end   string
}

func loadDebit(ctx context.Context, tx *sql.Tx, i Issuer, g Grant) (grantDebit, error) {
	debit := grantDebit{amount: g.Amount, start: timestamp(g.NotBefore), end: timestamp(g.NotAfter)}
	var chain, incarnation, sub, start, end string
	var epoch, amount, used dbUint
	err := tx.QueryRowContext(ctx, `SELECT chain, incarnation, subscription, epoch, grant_amount, grant_start, grant_end, grant_used
    FROM managed_usage_outbox WHERE grant_id = ?
    ORDER BY chain DESC, incarnation DESC, seq DESC LIMIT 1`, g.ID).Scan(&chain, &incarnation, &sub, &epoch, &amount, &start, &end, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return debit, nil
	}
	if err != nil {
		return debit, err
	}
	if chain != i.Chain {
		return debit, ErrScope
	}
	if incarnation != i.Incarnation {
		return debit, ErrStale
	}
	if sub != g.Subscription || uint64(epoch) != g.Epoch || uint64(amount) != debit.amount || start != debit.start || end != debit.end {
		return debit, ErrConflict
	}
	if used > amount {
		return debit, ErrStorage
	}
	debit.used = uint64(used)
	return debit, nil
}

const eventFields = `seq, subscription, local_binding, epoch, COALESCE(grant_id, ''), up_bytes, down_bytes, observed_at`

func scanEvent(row interface{ Scan(...any) error }) (Event, error) {
	var e Event
	var seq, epoch, up, down dbUint
	var observed string
	if err := row.Scan(&seq, &e.Subscription, &e.LocalBinding, &epoch, &e.GrantID, &up, &down, &observed); err != nil {
		return Event{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, observed)
	if err != nil || !validTime(t) || observed != timestamp(t) || seq == 0 || math.MaxUint64-uint64(up) < uint64(down) ||
		!validUUID(e.Subscription) || !validOptionalUUID(e.GrantID) || !validID(e.LocalBinding) {
		return Event{}, ErrStorage
	}
	e.Seq, e.Epoch, e.Up, e.Down, e.ObservedAt = uint64(seq), uint64(epoch), uint64(up), uint64(down), t.UTC()
	return e, nil
}

func timestamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func validOptionalUUID(id string) bool { return id == "" || validUUID(id) }

func insertEvent(ctx context.Context, tx *sql.Tx, i Issuer, source string, e Event, debit grantDebit) error {
	var grantID, grantAmount, grantStart, grantEnd, grantUsed any
	if e.GrantID != "" {
		grantID, grantAmount = e.GrantID, dbUint(debit.amount).bytes()
		grantStart, grantEnd, grantUsed = debit.start, debit.end, dbUint(debit.used).bytes()
	}
	return oneRow(tx.ExecContext(ctx, `INSERT INTO managed_usage_outbox
    (chain, incarnation, seq, source_id, subscription, local_binding, epoch, up_bytes, down_bytes,
     observed_at, grant_id, grant_amount, grant_start, grant_end, grant_used)
    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		i.Chain, i.Incarnation, dbUint(e.Seq).bytes(), source, e.Subscription, e.LocalBinding,
		dbUint(e.Epoch).bytes(), dbUint(e.Up).bytes(), dbUint(e.Down).bytes(), timestamp(e.ObservedAt),
		grantID, grantAmount, grantStart, grantEnd, grantUsed))
}
