package usage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

var (
	issuer = canonicalIssuer()
	reader = Reader{Issuer: issuer, ID: "fixture-reader"}
	when   = time.Date(2026, 12, 24, 11, 0, 0, 123, time.UTC)
)

func fixture(id string) (Delta, Binding) {
	d := Delta{SourceID: id, Subscription: subA, LocalBinding: "binding-a", Epoch: 9, Up: 7, Down: 3, ObservedAt: when}
	return d, Binding{Issuer: issuer, Subscription: d.Subscription, LocalBinding: d.LocalBinding, Epoch: d.Epoch, Mode: Unlimited}
}

func openTest(t *testing.T, path string) (*sql.DB, *Store) {
	t.Helper()
	db, err := sql.Open("sqlite3", path+"?_busy_timeout=10000&_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	return db, s
}

func bindTest(t *testing.T) (*sql.DB, *Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	db, s := openTest(t, path)
	if err := s.Bind(t.Context(), reader); err != nil {
		t.Fatal(err)
	}
	return db, s, path
}

func appendIs(t *testing.T, ctx context.Context, s *Store, r Reader, d Delta, b Binding, want uint64) {
	t.Helper()
	if got, err := s.Append(ctx, r, d, b); err != nil || got != want {
		t.Fatalf("append = %d, %v; want %d", got, err, want)
	}
}

func errIs(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v; want %v", got, want)
	}
}

func TestAppendIdentitySurvivesSQLiteReopen(t *testing.T) {
	db, store, path := bindTest(t)
	ctx := t.Context()
	a, binding := fixture("sample-a")
	b, _ := fixture("sample-b") // Same payload and timestamp, different observation.
	appendIs(t, ctx, store, reader, a, binding, 1)
	appendIs(t, ctx, store, reader, b, binding, 2)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, store = openTest(t, path)
	if err := store.Bind(ctx, reader); err != nil {
		t.Fatal(err)
	}
	a.ObservedAt = a.ObservedAt.In(time.FixedZone("local", 3600))
	appendIs(t, ctx, store, reader, a, binding, 1)
	a.Down++
	seq, err := store.Append(ctx, reader, a, binding)
	errIs(t, err, ErrConflict)
	if seq != 0 {
		t.Fatalf("rejected retry returned seq %d", seq)
	}
	c, _ := fixture("sample-c")
	c.Up, c.Down = 0, 0
	appendIs(t, ctx, store, reader, c, binding, 3)
}

func TestFiniteDebitIsScopedAndRetrySafe(t *testing.T) {
	db, store, path := bindTest(t)
	ctx := t.Context()
	a, binding := fixture("sample-a")
	g := Grant{ID: grantA, Issuer: issuer, Subscription: a.Subscription, Epoch: a.Epoch, Amount: 14, NotBefore: when, NotAfter: when.Add(time.Hour)}
	binding.Mode, binding.Grant = Finite, &g
	_, err := store.Append(ctx, reader, a, binding)
	errIs(t, err, ErrConflict) // A finite event must name the actual grant.
	a.GrantID = g.ID
	_, err = store.Append(ctx, reader, a, Binding{Issuer: issuer, Subscription: a.Subscription, LocalBinding: a.LocalBinding, Epoch: a.Epoch, Mode: Unlimited})
	errIs(t, err, ErrConflict)
	wrong := g
	wrong.Issuer.Node = nodeB
	binding.Grant = &wrong
	_, err = store.Append(ctx, reader, a, binding)
	errIs(t, err, ErrScope)
	wrong = g
	wrong.Epoch++
	_, err = store.Append(ctx, reader, a, binding)
	errIs(t, err, ErrStale)
	binding.Grant = &g
	b := a
	b.ObservedAt = g.NotAfter
	_, err = store.Append(ctx, reader, b, binding)
	errIs(t, err, ErrConflict)
	b.ObservedAt = when.Add(-time.Nanosecond)
	_, err = store.Append(ctx, reader, b, binding)
	errIs(t, err, ErrConflict)
	appendIs(t, ctx, store, reader, a, binding, 1)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, store = openTest(t, path)
	appendIs(t, ctx, store, reader, a, binding, 1)
	changed := g
	changed.Amount++
	binding.Grant = &changed
	_, err = store.Append(ctx, reader, a, binding)
	errIs(t, err, ErrConflict)
	binding.Grant = &g
	b = a
	b.SourceID = "sample-b"
	b.Up, b.Down = 4, 1
	_, err = store.Append(ctx, reader, b, binding)
	errIs(t, err, ErrConflict) // Remaining is 4, not the original 14.
	b.Down = 0
	appendIs(t, ctx, store, reader, b, binding, 2)
	appendIs(t, ctx, store, reader, a, binding, 1) // Exact replay even when exhausted.
	c := b
	c.SourceID, c.Up = "sample-c", 1
	_, err = store.Append(ctx, reader, c, binding)
	errIs(t, err, ErrConflict)
	c.Epoch++
	_, err = store.Append(ctx, reader, c, binding)
	errIs(t, err, ErrStale)
	newGrant := g
	newGrant.ID, newGrant.Epoch, newGrant.Amount = grantB, c.Epoch, 1
	binding.Grant, binding.Epoch, c.GrantID = &newGrant, c.Epoch, newGrant.ID
	appendIs(t, ctx, store, reader, c, binding, 3)
}

func TestUnsignedValuesAreExactAndOverflowFailsClosed(t *testing.T) {
	_, store, _ := bindTest(t)
	d, b := fixture("sample-max")
	d.Up, d.Down, d.Epoch, b.Epoch = ^uint64(0), 1, ^uint64(0), ^uint64(0)
	_, err := store.Append(t.Context(), reader, d, b)
	errIs(t, err, ErrOverflow)
	d.Down = 0
	appendIs(t, t.Context(), store, reader, d, b, 1)
	appendIs(t, t.Context(), store, reader, d, b, 1)
	d.Up--
	_, err = store.Append(t.Context(), reader, d, b)
	errIs(t, err, ErrConflict)
}

func TestSQLiteCommitFailureReturnsNoSequenceAndRollsBack(t *testing.T) {
	db, s, path := bindTest(t)
	ctx := t.Context()
	// Keep the fixture PRAGMA and the following store transaction on the
	// same database/sql connection. The trigger inserts an orphan; SQLite
	// checks that foreign key only when committing this transaction.
	db.SetMaxOpenConns(1)
	execTest(t, db, `CREATE TRIGGER fixture_fail_commit AFTER UPDATE OF last_seq ON managed_usage_cursor
    WHEN NEW.chain = '`+chainA+`' BEGIN
      INSERT INTO managed_usage_outbox (chain, incarnation, seq, source_id, subscription, local_binding,
        epoch, up_bytes, down_bytes, observed_at)
      SELECT chain, '`+incB+`', seq, source_id, subscription, local_binding,
        epoch, up_bytes, down_bytes, observed_at FROM managed_usage_outbox
      WHERE chain = NEW.chain AND incarnation = NEW.incarnation AND seq = NEW.last_seq;
    END`)
	execTest(t, db, `PRAGMA defer_foreign_keys=ON`)
	d, b := fixture("commit-failure")
	n, err := s.Append(ctx, reader, d, b)
	var sqliteErr sqlite3.Error
	if n != 0 || !errors.As(err, &sqliteErr) || sqliteErr.ExtendedCode != sqlite3.ErrConstraintForeignKey {
		t.Fatalf("failed commit returned %d, %v; want no sequence and foreign-key failure", n, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, s = openTest(t, path)
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM managed_usage_outbox`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed commit left %d rows: %v", count, err)
	}
	pendingIs(t, s, issuer, 4)
	execTest(t, db, `DROP TRIGGER fixture_fail_commit`)
	appendIs(t, ctx, s, reader, d, b, 1)
}
