package usage

import (
	"context"
	"database/sql"
	"strconv"
)

// Batch is the nonempty CE UsageBatch projection returned by Pending or
// PendingUnsent when there is work. A zero Batch must not be sent.
type Batch struct {
	Incarnation string  `json:"agentIncarnation"`
	FirstSeq    uint64  `json:"firstSeq,string"`
	Events      []Event `json:"events"`

	issuer   Issuer     // Local handoff provenance; neither field is in CE JSON.
	selected batchRange // Exact range issued by this Store selection.
}

type batchRange struct {
	first dbUint
	count int
}

// Ack is a decoded CE UsageAck. The adapter supplies the independently
// authenticated request issuer to Acknowledge, not a scope inferred from Ack.
type Ack struct {
	Incarnation string `json:"agentIncarnation"`
	Seq         string `json:"ackSeq"`
}

// Pending selects a contiguous prefix of the unacknowledged suffix. It does
// not grant ACK eligibility. Pending again retransmits byte-identical events
// until a valid ACK is committed, including following restart.
func (s *Store) Pending(ctx context.Context, i Issuer, limit int) (Batch, error) {
	return s.selectBatch(ctx, i, limit, false)
}

// PendingUnsent selects a bounded, contiguous slice starting just above the
// durable sent ceiling. Use it for recovery when an authenticated cumulative
// ACK is ahead of that ceiling and Pending keeps replaying a shorter prefix.
// This does not acknowledge the prefix or infer that the server committed it.
// Hand off and MarkSent this exact batch before trying to accept a valid ACK.
func (s *Store) PendingUnsent(ctx context.Context, i Issuer, limit int) (Batch, error) {
	return s.selectBatch(ctx, i, limit, true)
}

func (s *Store) selectBatch(ctx context.Context, i Issuer, limit int, unsent bool) (Batch, error) {
	if !i.valid() || limit <= 0 {
		return Batch{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Batch{}, err
	}
	defer tx.Rollback()
	c, err := current(ctx, tx, i)
	if err != nil {
		return Batch{}, err
	}
	r := planRange(c, limit, unsent)
	if r.count == 0 {
		return Batch{}, nil
	}
	events, err := loadEvents(ctx, tx, i, r.first, r.count)
	if err != nil {
		return Batch{}, err
	}
	if err := tx.Commit(); err != nil {
		return Batch{}, err
	}
	return Batch{Incarnation: i.Incarnation, FirstSeq: uint64(r.first), Events: events, issuer: i, selected: r}, nil
}

func planRange(c cursor, limit int, unsent bool) batchRange {
	floor := c.ack
	if unsent {
		floor = c.sent
	}
	if floor >= c.last {
		return batchRange{}
	}
	return batchRange{first: floor + 1, count: int(min(uint64(limit), uint64(c.last-floor)))}
}

// MarkSent records a contiguous handoff to authenticated transport. Call
// only after handing off this exact batch and before admitting any ACK. It
// may extend the persisted sent ceiling or be a matching retransmission. An
// uncertain handoff can be retried from Pending; it never advances the ACK.
func (s *Store) MarkSent(ctx context.Context, i Issuer, b Batch) error {
	if !i.valid() || !validUUID(b.Incarnation) || b.FirstSeq == 0 || len(b.Events) == 0 {
		return ErrInvalid
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		c, err := current(ctx, tx, i)
		if err != nil {
			return err
		}
		if err := matchIssuer(i, b.issuer); err != nil {
			return err
		}
		if b.Incarnation != i.Incarnation {
			return ErrStale
		}
		if err := checkSentRange(c, b); err != nil {
			return err
		}
		events, err := loadEvents(ctx, tx, i, b.selected.first, b.selected.count)
		if err != nil {
			return err
		}
		for idx, e := range events {
			if e != b.Events[idx] {
				return ErrConflict
			}
		}
		last := dbUint(events[len(events)-1].Seq)
		if last <= c.sent {
			return nil
		}
		return oneRow(tx.ExecContext(ctx, `UPDATE managed_usage_cursor SET sent_seq = ?
      WHERE chain = ? AND incarnation = ?`, last.bytes(), i.Chain, i.Incarnation))
	})
}

func checkSentRange(c cursor, b Batch) error {
	first := dbUint(b.FirstSeq)
	count := len(b.Events)
	if first == 0 || count == 0 || b.selected != (batchRange{first: first, count: count}) ||
		first > c.last || uint64(count-1) > uint64(c.last-first) || (first > c.sent && first-c.sent != 1) {
		return ErrConflict
	}
	return nil
}

// Acknowledge dequeues only the committed prefix of the current, authenticated
// request stream, no farther than the durable sent ceiling. Dequeue is logical:
// exact replay receipts and grant consumption remain durable after ACK.
func (s *Store) Acknowledge(ctx context.Context, i Issuer, ack Ack) error {
	if !i.valid() || !validUUID(ack.Incarnation) {
		return ErrInvalid
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		c, err := current(ctx, tx, i)
		if err != nil {
			return err
		}
		if ack.Incarnation != i.Incarnation {
			return ErrStale
		}
		n, err := parseAckSeq(ack.Seq)
		if err != nil {
			return err
		}
		advance, err := checkAck(c, n)
		if err != nil || !advance {
			return err
		}
		return oneRow(tx.ExecContext(ctx, `UPDATE managed_usage_cursor SET ack_seq = ?
      WHERE chain = ? AND incarnation = ?`, n.bytes(), i.Chain, i.Incarnation))
	})
}

func checkAck(c cursor, n dbUint) (bool, error) {
	switch {
	case n < c.ack:
		return false, ErrStale
	case n > c.sent:
		return false, ErrConflict
	default:
		return n > c.ack, nil
	}
}

func parseAckSeq(s string) (dbUint, error) {
	if len(s) == 0 || len(s) > 20 || (len(s) != 1 && s[0] == '0') {
		return 0, ErrInvalid
	}
	for j := range len(s) {
		if s[j] < '0' || s[j] > '9' {
			return 0, ErrInvalid
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, ErrInvalid
	}
	return dbUint(n), nil
}

func loadEvents(ctx context.Context, tx *sql.Tx, i Issuer, first dbUint, n int) ([]Event, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+eventFields+` FROM managed_usage_outbox
    WHERE chain = ? AND incarnation = ? AND seq >= ? ORDER BY seq LIMIT ?`, i.Chain, i.Incarnation, first.bytes(), n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		if e.Seq != uint64(first)+uint64(len(events)) {
			return nil, ErrStorage
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(events) != n {
		return nil, ErrStorage
	}
	return events, nil
}
