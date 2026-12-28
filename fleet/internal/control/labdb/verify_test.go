package labdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/migrations"
)

func TestVerifyAcceptsRegisteredLedgerWithColumnUpdate(t *testing.T) {
	fixture := validFixture(t)
	db := openFixture(t, fixture)
	if err := Verify(t.Context(), db); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !fixture.committed || fixture.rolledBack || !fixture.nodeRead {
		t.Fatal("preflight did not finish its read-only transaction and column probe")
	}
}

func TestVerifyRejectsUnsafeSessions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index int
		want  error
	}{
		{"wrong database", 0, errTarget},
		{"wrong or privileged role", 1, errTarget},
		{"wrong major version", 2, errVersion},
		{"synchronous commit not on", 3, errDurability},
		{"server transaction not read-only", 4, errTransaction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := validFixture(t)
			f.session[tc.index] = false
			wantRejected(t, f, tc.want)
			if f.nodeRead {
				t.Fatal("an unsafe session reached the node probe")
			}
		})
	}
}

func TestVerifyRejectsInexactLedger(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*fixture)
	}{
		{"empty", func(f *fixture) { f.ledger = nil }},
		{"missing", func(f *fixture) { f.ledger = f.ledger[1:] }},
		{"extra", func(f *fixture) { f.ledger = append(f.ledger, []driver.Value{int64(-1), f.ledger[0][1]}) }},
		{"duplicate", func(f *fixture) { f.ledger[1] = f.ledger[0] }},
		{"wrong checksum", func(f *fixture) { f.ledger[0][1].([]byte)[0] ^= 0xff }},
		{"short checksum", func(f *fixture) { f.ledger[0][1] = f.ledger[0][1].([]byte)[:31] }},
		{"null checksum", func(f *fixture) { f.ledger[0][1] = nil }},
		{"text checksum", func(f *fixture) { f.ledger[0][1] = string(f.ledger[0][1].([]byte)) }},
		{"invalid version", func(f *fixture) { f.ledger[0][0] = "unknown" }},
		{"read interrupted after matching rows", func(f *fixture) { f.streamFail = "ledger" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := validFixture(t)
			tc.mutate(f)
			wantRejected(t, f, errLedger)
		})
	}
}

func TestVerifyRejectsMissingSchemaPrivileges(t *testing.T) {
	f := validFixture(t)
	f.access[0] = false
	wantRejected(t, f, errAccess)
	if f.nodeRead {
		t.Fatal("invalid schema privileges reached the node probe")
	}
}

func TestVerifyRedactsStorageFailures(t *testing.T) {
	for _, tc := range []struct {
		step string
		want error
	}{
		{"connect", errTransaction}, {"begin", errTransaction}, {"session", errSession},
		{"access", errAccess}, {"ledger", errLedger}, {"node", errAccess}, {"commit", errTransaction},
	} {
		t.Run(tc.step, func(t *testing.T) {
			f := validFixture(t)
			f.failAt = tc.step
			wantRejected(t, f, tc.want)
		})
	}
	t.Run("node result stream", func(t *testing.T) {
		f := validFixture(t)
		f.streamFail = "node"
		wantRejected(t, f, errAccess)
	})
}

func TestVerifyRejectsMissingDBAndCancelledContext(t *testing.T) {
	if err := Verify(t.Context(), nil); err != errTransaction {
		t.Fatalf("nil database: %v", err)
	}
	f := validFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Verify(ctx, openFixture(t, f)); err != errTransaction || f.begun {
		t.Fatalf("cancelled context (transaction opened: %v): %v", f.begun, err)
	}
}

func wantRejected(t *testing.T, f *fixture, want error) {
	t.Helper()
	if err := Verify(t.Context(), openFixture(t, f)); err != want {
		t.Errorf("Verify: %v; want fixed error %v", err, want)
	}
	if f.committed || (f.begun && f.failAt != "commit" && !f.rolledBack) {
		t.Fatal("failed preflight did not abort its transaction")
	}
}

// The connector exercises database/sql transactions, scanning, and result
// streams without depending on the real PostgreSQL driver or a server.
type fixture struct {
	session []driver.Value
	access  []driver.Value
	ledger  [][]driver.Value

	failAt     string
	streamFail string
	begun      bool
	committed  bool
	rolledBack bool
	nodeRead   bool
}

func validFixture(t *testing.T) *fixture {
	t.Helper()
	plan, err := migrations.RegisteredPlan()
	if err != nil || len(plan) == 0 {
		t.Fatalf("invalid fixture migration plan: %v", err)
	}
	f := &fixture{
		session: []driver.Value{true, true, true, true, true},
		access:  []driver.Value{true},
	}
	// Use reverse order: the preflight checks a set, not driver row order.
	for i := len(plan) - 1; i >= 0; i-- {
		m := plan[i]
		digest := sha256.Sum256([]byte(m.SQL))
		f.ledger = append(f.ledger, []driver.Value{int64(m.Version), digest[:]})
	}
	return f
}

func openFixture(t *testing.T, f *fixture) *sql.DB {
	t.Helper()
	db := sql.OpenDB(f)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

var driverFailure = errors.New("synthetic confidential driver detail")

func (f *fixture) Connect(context.Context) (driver.Conn, error) {
	if f.failAt == "connect" {
		return nil, driverFailure
	}
	return f, nil
}

func (*fixture) Driver() driver.Driver { return nil }
func (*fixture) Close() error          { return nil }
func (*fixture) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (*fixture) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected default transaction")
}
func (f *fixture) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if !opts.ReadOnly || opts.Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) {
		return nil, errors.New("preflight must use a read-only repeatable-read transaction")
	}
	if f.failAt == "begin" {
		return nil, driverFailure
	}
	f.begun = true
	return f, nil
}
func (f *fixture) Commit() error {
	if f.failAt == "commit" {
		return driverFailure
	}
	f.committed = true
	return nil
}
func (f *fixture) Rollback() error {
	f.rolledBack = true
	return nil
}
func (f *fixture) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := strings.ToLower(strings.Join(strings.Fields(query), " "))
	if !f.begun || f.committed || f.rolledBack || !strings.HasPrefix(q, "select ") ||
		strings.Contains(q, "for update") || strings.Contains(q, "pg_advisory") {
		return nil, errors.New("unexpected preflight SQL")
	}
	var step string
	var rows *fixtureRows
	switch {
	case strings.Contains(q, "from pg_catalog.pg_roles"):
		step = "session"
		for _, required := range []string{"fleet_neutral_lab", "fleet_neutral", "current_user", "rolsuper", "rolcreatedb", "rolcreaterole", "rolbypassrls", "server_version_num", "synchronous_commit", "transaction_read_only"} {
			if !strings.Contains(q, required) {
				return nil, errors.New("missing session condition")
			}
		}
		rows = &fixtureRows{columns: make([]string, len(f.session)), values: [][]driver.Value{f.session}}
	case strings.Contains(q, "has_column_privilege"):
		step = "access"
		if !strings.Contains(q, "'fleet_core.node', 'revision', 'update'") ||
			strings.Contains(q, "has_table_privilege") {
			return nil, errors.New("incorrect privilege probe for column-only UPDATE")
		}
		rows = &fixtureRows{columns: make([]string, len(f.access)), values: [][]driver.Value{f.access}}
	case strings.Contains(q, "from fleet_core.schema_migrations"):
		step = "ledger"
		if !strings.Contains(q, "select version, sha256 ") || !strings.HasSuffix(q, "limit $1") ||
			len(args) != 1 {
			return nil, errors.New("expected a bounded ledger bytea projection")
		}
		rows = &fixtureRows{columns: []string{"version", "sha256"}, values: f.ledger}
	case strings.Contains(q, "from fleet_core.node"):
		step = "node"
		if !strings.HasSuffix(q, "limit 0") {
			return nil, errors.New("node column probe must not read rows")
		}
		columns := []string{"id::text", "status", "revision::text", "active", "enrolled_fingerprint", "enrolled_incarnation::text", "enrolled_generation", "current_fingerprint", "current_incarnation::text", "current_generation"}
		if !strings.HasPrefix(q, "select "+strings.Join(columns, ", ")+" from ") {
			return nil, errors.New("incomplete node column projection")
		}
		f.nodeRead = true
		rows = &fixtureRows{columns: columns}
	default:
		return nil, errors.New("unexpected preflight query")
	}
	if f.failAt == step {
		return nil, driverFailure
	}
	if f.streamFail == step {
		rows.finalError = driverFailure
	}
	return rows, nil
}

type fixtureRows struct {
	columns    []string
	values     [][]driver.Value
	finalError error
}

func (r *fixtureRows) Columns() []string { return r.columns }
func (*fixtureRows) Close() error        { return nil }
func (r *fixtureRows) Next(dest []driver.Value) error {
	if len(r.values) != 0 {
		copy(dest, r.values[0])
		r.values = r.values[1:]
		return nil
	}
	if r.finalError != nil {
		return r.finalError
	}
	return io.EOF
}
