// Package pgrepo implements the E02 neutral enrollment owner on PostgreSQL.
package pgrepo

import (
	"context"
	"database/sql"
	"errors"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

type Repository struct{ db *sql.DB }

var _ enrollment.Repository = (*Repository)(nil)

// New uses the caller's PostgreSQL connection pool. The caller owns its lifetime.
func New(db *sql.DB) *Repository { return &Repository{db: db} }

// Transact runs apply once on the calling goroutine, without retrying failures.
func (r *Repository) Transact(ctx context.Context, apply func(enrollment.Tx) error) error {
	if apply == nil {
		return enrollment.ErrUnavailable
	}
	return r.transact(ctx, func(tx *ownerTx) error { return apply(tx) })
}

func (r *Repository) transact(ctx context.Context, apply func(*ownerTx) error) error {
	if r == nil || r.db == nil || ctx.Err() != nil {
		return enrollment.ErrUnavailable
	}
	dbtx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return storeError(err)
	}
	defer dbtx.Rollback() // Also releases locks on callback panic; no-op after commit.
	tx := &ownerTx{db: dbtx, ctx: ctx}
	if err := apply(tx); err != nil {
		return err // Preserve the exact callback error, even if rollback fails.
	}
	if tx.failed != nil {
		return tx.failed // A failed operation may not commit even if ignored.
	}
	return storeError(dbtx.Commit())
}

type ownerTx struct {
	db     *sql.Tx
	ctx    context.Context
	failed error
}

func storeError(err error) error {
	if err == nil {
		return nil
	}
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		switch state.SQLState() {
		case "23505", "40001", "40P01": // unique violation, serialization failure, deadlock
			return enrollment.ErrConflict
		}
	}
	return enrollment.ErrUnavailable // Don't expose driver diagnostics.
}
