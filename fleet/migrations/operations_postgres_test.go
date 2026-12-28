package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/operations"
)

const (
	operationOwner   = "10000000-0000-4000-8000-000000000001"
	operationTarget  = "10000000-0000-4000-8000-000000000002"
	operationKey     = "10000000-0000-4000-8000-000000000003"
	operationWorker  = "10000000-0000-4000-8000-000000000004"
	operationOther   = "10000000-0000-4000-8000-000000000005"
	fixtureRedaction = "fixture-not-for-output"
)

func TestPostgres17Operations(t *testing.T) {
	if os.Getenv("FLEET_TEST_POSTGRES") != "1" {
		t.Skip("set FLEET_TEST_POSTGRES=1 to run against a disposable local PostgreSQL 17 container")
	}
	pg := startPostgres17(t)
	script, err := RegisteredBootstrapSQL()
	if err != nil {
		t.Fatal(err)
	}
	scope := operations.Scope{OwnerID: operationOwner, TargetID: operationTarget, Kind: operations.EdgeMove}
	fingerprint := operations.Fingerprint([]byte(`{"expectedSourceRevision":"9","expectedTargetRevision":"21"}`))
	changed := operations.Fingerprint([]byte(`{"expectedSourceRevision":"9","expectedTargetRevision":"22"}`))
	pending := operations.State{Phase: "PLAN", Status: "PENDING"}
	reserved := operations.State{Phase: "RESERVED", Status: "RUNNING"}
	paused := operations.State{Phase: "PLAN", Status: "PAUSED"}
	startDB := func(t *testing.T, name string) (string, *sql.DB, *operations.Store) {
		t.Helper()
		db := pg.createDB(t, name)
		pg.must(t, db, script)
		pool := pg.operationPool(t, db)
		return db, pool, operations.New(pool)
	}

	t.Run("scoped_replay_and_exact_cas_after_reconnect", func(t *testing.T) {
		db, pool, store := startDB(t, "fleet_ops_replay")
		first, replayed, err := store.Start(t.Context(), scope, operationKey, fingerprint)
		if err != nil || replayed || first.ID == "" || first.Revision != 1 || first.State != pending {
			t.Fatalf("start = %+v, %v, %v", first, replayed, err)
		}
		if op, replayed, err := store.Start(t.Context(), scope, operationKey, fingerprint); err != nil || !replayed || op != first {
			t.Fatalf("initial replay = %+v, %v, %v", op, replayed, err)
		}
		if op, replayed, err := store.Start(t.Context(), scope, operationKey, changed); !errors.Is(err, operations.ErrIdempotencyConflict) || replayed || op != (operations.Operation{}) {
			t.Fatalf("different request = %+v, %v, %v", op, replayed, err)
		}
		for _, other := range []operations.Scope{
			{OwnerID: operationOther, TargetID: scope.TargetID, Kind: scope.Kind},
			{OwnerID: scope.OwnerID, TargetID: operationOther, Kind: scope.Kind},
			{OwnerID: scope.OwnerID, TargetID: scope.TargetID, Kind: operations.EdgeMoveRollback},
		} {
			if got, err := store.Get(t.Context(), other, first.ID); !errors.Is(err, operations.ErrNotFound) || got != (operations.Operation{}) {
				t.Fatalf("foreign read = %+v, %v", got, err)
			}
			if got, err := store.Advance(t.Context(), other, operationWorker, first, reserved); !errors.Is(err, operations.ErrStaleRevision) || got != (operations.Operation{}) {
				t.Fatalf("foreign CAS = %+v, %v", got, err)
			}
			if op, replayed, err := store.Start(t.Context(), other, operationKey, changed); err != nil || replayed || op.ID == first.ID || op.Revision != 1 {
				t.Fatalf("key in another scope = %+v, %v, %v", op, replayed, err)
			}
		}
		for _, expected := range []operations.Operation{
			{ID: first.ID, Revision: 2, State: pending},
			{ID: first.ID, Revision: 1, State: paused},
			{ID: first.ID, Revision: 1, State: operations.State{Phase: "RESERVED", Status: "PENDING"}},
		} {
			if got, err := store.Advance(t.Context(), scope, operationWorker, expected, reserved); !errors.Is(err, operations.ErrStaleRevision) || got != (operations.Operation{}) {
				t.Fatalf("inexact CAS = %+v, %v", got, err)
			}
		}
		last, err := store.Advance(t.Context(), scope, operationWorker, first, reserved)
		if err != nil || last.ID != first.ID || last.Revision != 2 || last.State != reserved {
			t.Fatalf("advance = %+v, %v", last, err)
		}
		if got, err := store.Advance(t.Context(), scope, operationWorker, first, paused); !errors.Is(err, operations.ErrStaleRevision) || got != (operations.Operation{}) {
			t.Fatalf("old CAS = %+v, %v", got, err)
		}
		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
		store = operations.New(pg.operationPool(t, db))
		if got, err := store.Get(t.Context(), scope, first.ID); err != nil || got != last {
			t.Fatalf("read after reconnect = %+v, %v", got, err)
		}
		if op, replayed, err := store.Start(t.Context(), scope, operationKey, fingerprint); err != nil || !replayed || op != last {
			t.Fatalf("replay after reconnect = %+v, %v, %v", op, replayed, err)
		}
		if got := pg.must(t, db, `SELECT a.revision, a.actor_id, a.phase, a.status FROM fleet_core.outbox b
JOIN fleet_core.audit a USING (operation_id, revision) JOIN fleet_core.operation o ON o.id = a.operation_id
WHERE o.owner_id = '10000000-0000-4000-8000-000000000001' AND o.target_id = '10000000-0000-4000-8000-000000000002' AND o.kind = 'EDGE_MOVE'
ORDER BY a.revision;`); got != "1|"+operationOwner+"|PLAN|PENDING\n2|"+operationWorker+"|RESERVED|RUNNING" {
			t.Fatalf("outbox did not refer to exact audit snapshots: %s", got)
		}
		assertOperationCounts(t, pg, db, "4|5|5")
	})

	t.Run("outbox_failure_rolls_back_start_and_cas", func(t *testing.T) {
		db, _, store := startDB(t, "fleet_ops_failure")
		pg.must(t, db, `CREATE FUNCTION fleet_core.fixture_outbox_failure() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.revision = 1 THEN RAISE EXCEPTION 'fixture-not-for-output'; END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER fixture_outbox_failure BEFORE INSERT ON fleet_core.outbox
    FOR EACH ROW EXECUTE FUNCTION fleet_core.fixture_outbox_failure();`)
		// Confirm the injected cause at the SQL boundary; the adapter must hide it.
		pg.wantError(t, db, `SELECT * FROM fleet_core.start_operation('10000000-0000-4000-8000-000000000001',
'10000000-0000-4000-8000-000000000002', 'EDGE_MOVE', '10000000-0000-4000-8000-000000000003', decode(repeat('00',32),'hex'));`, fixtureRedaction)
		if got, replayed, err := store.Start(t.Context(), scope, operationKey, fingerprint); err != operations.ErrUnavailable || replayed || got != (operations.Operation{}) {
			t.Fatalf("faulted start leaked details or returned a result: %v", err == operations.ErrUnavailable)
		}
		assertOperationCounts(t, pg, db, "0|0|0")
		pg.must(t, db, `ALTER TABLE fleet_core.outbox DISABLE TRIGGER fixture_outbox_failure;`)
		first, replayed, err := store.Start(t.Context(), scope, operationKey, fingerprint)
		if err != nil || replayed || first.Revision != 1 {
			t.Fatalf("retry after rollback = %+v, %v, %v", first, replayed, err)
		}
		pg.must(t, db, `ALTER TABLE fleet_core.outbox ENABLE TRIGGER fixture_outbox_failure;`)
		if got, err := store.Advance(t.Context(), scope, operationWorker, first, reserved); err != operations.ErrUnavailable || got != (operations.Operation{}) {
			t.Fatal("silently skipped outbox produced a successful CAS")
		}
		if got, err := store.Get(t.Context(), scope, first.ID); err != nil || got != first {
			t.Fatalf("CAS rollback left changed state: %+v, %v", got, err)
		}
		assertOperationCounts(t, pg, db, "1|1|1")
		pg.must(t, db, `DROP TRIGGER fixture_outbox_failure ON fleet_core.outbox;`)
		if got, err := store.Advance(t.Context(), scope, operationWorker, first, reserved); err != nil || got.Revision != 2 || got.State != reserved {
			t.Fatalf("retry CAS after rollback = %+v, %v", got, err)
		}
		assertOperationCounts(t, pg, db, "1|2|2")
	})

	t.Run("concurrent_start_and_cas_have_one_writer_each", func(t *testing.T) {
		db, _, store := startDB(t, "fleet_ops_concurrent")
		type result struct {
			op       operations.Operation
			replayed bool
			err      error
		}
		for _, tc := range []struct {
			name   string
			key    string
			second operations.RequestHash
		}{
			{"identical", operationKey, fingerprint},
			{"different", operationOther, changed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var got [2]result
				pg.competeForOperation(t, db, func(i int) {
					hash := []operations.RequestHash{fingerprint, tc.second}[i]
					got[i].op, got[i].replayed, got[i].err = store.Start(t.Context(), scope, tc.key, hash)
				})
				if got[0].err != nil || got[0].replayed {
					got[0], got[1] = got[1], got[0]
				}
				if got[0].err != nil || got[0].replayed || got[0].op.Revision != 1 || got[0].op.State != pending {
					t.Fatalf("no winning start: %+v", got)
				}
				if tc.second == fingerprint {
					if got[1].err != nil || !got[1].replayed || got[1].op != got[0].op {
						t.Fatalf("loser did not replay the winning start: %+v", got)
					}
				} else if !errors.Is(got[1].err, operations.ErrIdempotencyConflict) || got[1].replayed || got[1].op != (operations.Operation{}) {
					t.Fatalf("loser did not conflict with winning start: %+v", got)
				}
			})
		}
		assertOperationCounts(t, pg, db, "2|2|2")
		first, replayed, err := store.Start(t.Context(), scope, operationKey, fingerprint)
		if err != nil || !replayed {
			t.Fatalf("could not find CAS fixture: %v, %v", replayed, err)
		}
		var got [2]result
		pg.competeForOperation(t, db, func(i int) {
			got[i].op, got[i].err = store.Advance(t.Context(), scope, operationWorker, first, []operations.State{reserved, paused}[i])
		})
		winner := 0
		if got[0].err != nil {
			winner = 1
		}
		if win, lose := got[winner], got[1-winner]; win.err != nil || win.op.Revision != 2 || win.op.State != []operations.State{reserved, paused}[winner] ||
			!errors.Is(lose.err, operations.ErrStaleRevision) || lose.op != (operations.Operation{}) {
			t.Fatalf("CAS race did not select one exact winner: %+v", got)
		}
		if last, err := store.Get(t.Context(), scope, first.ID); err != nil || last != got[winner].op {
			t.Fatalf("CAS readback does not match winner: %+v, %v", last, err)
		}
		assertOperationCounts(t, pg, db, "2|3|3")
	})
}

func assertOperationCounts(t *testing.T, pg postgresTest, db, want string) {
	t.Helper()
	if got := pg.must(t, db, `SELECT (SELECT count(*) FROM fleet_core.operation),
(SELECT count(*) FROM fleet_core.audit), (SELECT count(*) FROM fleet_core.outbox);`); got != want {
		t.Fatalf("counts operation|audit|outbox = %s; want %s", got, want)
	}
}

// A test-only database/sql transport. Every operation opens a real PostgreSQL
// session in the existing isolated container. psql 17's \bind uses PostgreSQL
// parameters, never SQL interpolation. Only the closed fixture argument alphabet
// is allowed in the psql meta-command; there are no production connections here.
type fixtureConnector struct {
	pg postgresTest
	db string
}

func (c fixtureConnector) Driver() driver.Driver                        { return c }
func (c fixtureConnector) Open(string) (driver.Conn, error)             { return fixtureConn{c}, nil }
func (c fixtureConnector) Connect(context.Context) (driver.Conn, error) { return c.Open("") }

func (pg postgresTest) operationPool(t *testing.T, db string) *sql.DB {
	t.Helper()
	pool := sql.OpenDB(fixtureConnector{pg, db})
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

type fixtureConn struct{ fixtureConnector }

func (fixtureConn) Prepare(string) (driver.Stmt, error) { return nil, errors.ErrUnsupported }
func (fixtureConn) Begin() (driver.Tx, error)           { return nil, errors.ErrUnsupported }
func (fixtureConn) Close() error                        { return nil }

var bindToken = regexp.MustCompile(`\A[a-zA-Z0-9_-]+\z`)

func (c fixtureConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var input strings.Builder
	fmt.Fprintf(&input, "%s\n\\bind", strings.TrimSuffix(strings.TrimSpace(query), ";"))
	for _, arg := range args {
		token := fmt.Sprint(arg.Value)
		if !bindToken.MatchString(token) {
			return nil, errors.New("non-fixture PostgreSQL argument")
		}
		fmt.Fprintf(&input, " %s", token)
	}
	input.WriteString("\n\\g\n")
	cmd := c.pg.psql(ctx, c.db)
	cmd.Stdin = strings.NewReader(input.String())
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("psql fixture: %w: %s", err, out)
	}
	r := &fixtureRows{}
	if line := strings.TrimSpace(string(out)); line != "" {
		if strings.Contains(line, "\n") {
			return nil, errors.New("expected a single PostgreSQL fixture row")
		}
		r.row = strings.Split(line, "|")
	}
	// All adapter queries return the same projection, including the outcome.
	return r, nil
}

type fixtureRows struct{ row []string }

func (*fixtureRows) Columns() []string {
	return []string{"outcome", "operation_id", "revision", "phase", "status"}
}
func (*fixtureRows) Close() error { return nil }
func (r *fixtureRows) Next(dest []driver.Value) error {
	if r.row == nil {
		return io.EOF
	}
	if len(r.row) != len(dest) {
		return errors.New("unexpected PostgreSQL fixture projection")
	}
	for i, s := range r.row {
		if s != "" {
			dest[i] = s
		}
	}
	r.row = nil
	return nil
}
