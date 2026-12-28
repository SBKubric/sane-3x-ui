package usage

import (
	"context"
	"database/sql"
	"errors"
)

const (
	fenced = iota
	active
	retired
)

type cursor struct {
	reader          Reader
	state           int
	last, sent, ack dbUint
}

const selectCursor = `SELECT chain, incarnation, node, assignment, generation, reader,
  state, last_seq, sent_seq, ack_seq FROM managed_usage_cursor `

func loadCursor(ctx context.Context, tx *sql.Tx, where string, args ...any) (cursor, error) {
	var c cursor
	var generation dbUint
	i := &c.reader.Issuer
	err := tx.QueryRowContext(ctx, selectCursor+where, args...).Scan(
		&i.Chain, &i.Incarnation, &i.Node, &i.Assignment, &generation, &c.reader.ID,
		&c.state, &c.last, &c.sent, &c.ack,
	)
	i.Generation = uint64(generation)
	if err == nil && !c.reader.valid() {
		return cursor{}, ErrStorage
	}
	return c, err
}

func head(ctx context.Context, tx *sql.Tx, chain string) (cursor, error) {
	return loadCursor(ctx, tx, `WHERE chain = ? AND state <> 2`, chain)
}

func current(ctx context.Context, tx *sql.Tx, i Issuer) (cursor, error) {
	c, err := head(ctx, tx, i.Chain)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrScope
	}
	if err != nil {
		return c, err
	}
	return c, requireActive(i, c)
}

func requireActive(i Issuer, c cursor) error {
	if err := matchIssuer(i, c.reader.Issuer); err != nil {
		return err
	}
	if c.state != active {
		return ErrStale
	}
	return nil
}

// Bind records the first trusted current reader for a chain, or resumes the
// identical active binding. It never replaces or revives an existing binding.
func (s *Store) Bind(ctx context.Context, r Reader) error {
	if !r.valid() {
		return ErrInvalid
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		c, err := head(ctx, tx, r.Issuer.Chain)
		if errors.Is(err, sql.ErrNoRows) {
			return insertReader(ctx, tx, r)
		}
		if err != nil {
			return err
		}
		if err := requireActive(r.Issuer, c); err != nil {
			return err
		}
		if c.reader.ID != r.ID {
			return ErrScope
		}
		return nil
	})
}

// Replace moves an independently authorized chain to a fresh incarnation,
// conditional on the exact current head (active or fenced) and a generation
// at least as high as any retained stream for the next (chain,node,assignment).
// No cursor, receipt or grant transfers to the new stream.
func (s *Store) Replace(ctx context.Context, previous Issuer, next Reader) error {
	if !previous.valid() || !next.valid() {
		return ErrInvalid
	}
	i := next.Issuer
	if i.Chain != previous.Chain {
		return ErrScope
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		c, err := head(ctx, tx, previous.Chain)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrScope
		}
		if err != nil {
			return err
		}
		if err := matchIssuer(previous, c.reader.Issuer); err != nil {
			return err
		}
		if err := checkGeneration(i, func(chain, node, assignment string) (dbUint, error) {
			var high dbUint
			err := tx.QueryRowContext(ctx, `SELECT generation FROM managed_usage_cursor
        WHERE chain = ? AND node = ? AND assignment = ? ORDER BY generation DESC LIMIT 1`, chain, node, assignment).Scan(&high)
			return high, err
		}); err != nil {
			return err
		}
		_, err = loadCursor(ctx, tx, `WHERE chain = ? AND incarnation = ?`, i.Chain, i.Incarnation)
		if err == nil {
			return ErrStale
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := setState(ctx, tx, previous, retired); err != nil {
			return err
		}
		return insertReader(ctx, tx, next)
	})
}

func checkGeneration(i Issuer, highest func(chain, node, assignment string) (dbUint, error)) error {
	high, err := highest(i.Chain, i.Node, i.Assignment)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if dbUint(i.Generation) < high {
		return ErrStale
	}
	return nil
}

// Fence durably stops append, send and ACK for the exact current head. Only
// Replace with a fresh incarnation can follow a fence.
func (s *Store) Fence(ctx context.Context, i Issuer) error {
	if !i.valid() {
		return ErrInvalid
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		c, err := head(ctx, tx, i.Chain)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrScope
		}
		if err != nil {
			return err
		}
		if err := matchIssuer(i, c.reader.Issuer); err != nil {
			return err
		}
		if c.state == fenced {
			return nil
		}
		return setState(ctx, tx, i, fenced)
	})
}

func insertReader(ctx context.Context, tx *sql.Tx, r Reader) error {
	i := r.Issuer
	return oneRow(tx.ExecContext(ctx, `INSERT INTO managed_usage_cursor
    (chain, incarnation, node, assignment, generation, reader, state, last_seq, sent_seq, ack_seq)
    VALUES (?, ?, ?, ?, ?, ?, 1, x'0000000000000000', x'0000000000000000', x'0000000000000000')`,
		i.Chain, i.Incarnation, i.Node, i.Assignment, dbUint(i.Generation).bytes(), r.ID))
}

func setState(ctx context.Context, tx *sql.Tx, i Issuer, state int) error {
	return oneRow(tx.ExecContext(ctx, `UPDATE managed_usage_cursor SET state = ?
    WHERE chain = ? AND incarnation = ?`, state, i.Chain, i.Incarnation))
}
