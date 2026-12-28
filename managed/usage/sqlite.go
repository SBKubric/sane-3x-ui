package usage

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
)

const schema = `
CREATE TABLE IF NOT EXISTS managed_usage_cursor (
  chain TEXT NOT NULL,
  incarnation TEXT NOT NULL,
  node TEXT NOT NULL,
  assignment TEXT NOT NULL,
  generation BLOB NOT NULL CHECK (length(generation) = 8),
  reader TEXT NOT NULL,
  state INTEGER NOT NULL CHECK (state IN (0, 1, 2)),
  last_seq BLOB NOT NULL CHECK (length(last_seq) = 8),
  sent_seq BLOB NOT NULL CHECK (length(sent_seq) = 8 AND sent_seq <= last_seq),
  ack_seq BLOB NOT NULL CHECK (length(ack_seq) = 8 AND ack_seq <= sent_seq),
  PRIMARY KEY (chain, incarnation)
) STRICT, WITHOUT ROWID;
CREATE UNIQUE INDEX IF NOT EXISTS managed_usage_one_head
  ON managed_usage_cursor (chain) WHERE state <> 2;
CREATE INDEX IF NOT EXISTS managed_usage_generation_history
  ON managed_usage_cursor (chain, node, assignment, generation);
CREATE TABLE IF NOT EXISTS managed_usage_outbox (
  chain TEXT NOT NULL,
  incarnation TEXT NOT NULL,
  seq BLOB NOT NULL CHECK (length(seq) = 8 AND seq > x'0000000000000000'),
  source_id TEXT NOT NULL,
  subscription TEXT NOT NULL,
  local_binding TEXT NOT NULL,
  epoch BLOB NOT NULL CHECK (length(epoch) = 8),
  up_bytes BLOB NOT NULL CHECK (length(up_bytes) = 8),
  down_bytes BLOB NOT NULL CHECK (length(down_bytes) = 8),
  observed_at TEXT NOT NULL,
  grant_id TEXT,
  grant_amount BLOB,
  grant_start TEXT,
  grant_end TEXT,
  grant_used BLOB,
  CHECK (CASE WHEN grant_id IS NULL THEN
    grant_amount IS NULL AND grant_start IS NULL AND grant_end IS NULL AND grant_used IS NULL
  ELSE
    grant_amount IS NOT NULL AND length(grant_amount) = 8 AND grant_amount > x'0000000000000000'
    AND grant_start IS NOT NULL AND grant_end IS NOT NULL
    AND grant_used IS NOT NULL AND length(grant_used) = 8 AND grant_used <= grant_amount
  END),
  PRIMARY KEY (chain, incarnation, seq),
  UNIQUE (chain, incarnation, source_id),
  FOREIGN KEY (chain, incarnation) REFERENCES managed_usage_cursor (chain, incarnation)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS managed_usage_grant_last
  ON managed_usage_outbox (grant_id, chain, incarnation, seq) WHERE grant_id IS NOT NULL;
`

// Store borrows a SQLite database handle. Only this package may write its two
// tables. The caller owns database lifetime and durability settings.
type Store struct{ db *sql.DB }

// Open initializes only the two E06 tables and their indexes, atomically. It
// is explicit, never a panel migration, and does not bind or activate a REAL.
func Open(ctx context.Context, db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, ErrInvalid
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

// Take SQLite's write reservation before any read in a mutation. An empty
// UPDATE opens a write transaction without changing a row or firing triggers.
// This also serializes independent Store instances and avoids read-to-write
// upgrade races in SQLite's deferred transaction mode.
func (s *Store) write(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE managed_usage_cursor SET state = state WHERE 0`); err != nil {
		return err
	}
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SQLite INTEGER is signed. Fixed-width big-endian BLOBs preserve the whole
// CE/E07 uint64 range, with exact comparisons and indexed unsigned ordering.
type dbUint uint64

func (n dbUint) bytes() []byte { return binary.BigEndian.AppendUint64(nil, uint64(n)) }

func (n *dbUint) Scan(src any) error {
	b, ok := src.([]byte)
	if !ok || len(b) != 8 {
		return fmt.Errorf("%w: expected an eight-byte unsigned integer", ErrStorage)
	}
	*n = dbUint(binary.BigEndian.Uint64(b))
	return nil
}

func oneRow(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: expected one row changed", ErrStorage)
	}
	return nil
}
