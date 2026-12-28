package pgrepo

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

// A scriptable database/sql connector; it tests adapter behavior, not PG SQL,
// transaction durability or locking. Each connection gets its own script.
type step struct {
	kind, sql string
	args      []driver.Value
	row       []driver.Value
	result    driver.Result
	err       error
	hook      func()
}

type scriptConn struct {
	t     *testing.T
	steps []step
}

func (c *scriptConn) take(kind, query string, args []driver.NamedValue) step {
	c.t.Helper()
	if len(c.steps) == 0 {
		c.t.Errorf("unexpected %s (%s)", kind, query)
		return step{err: errors.New("unexpected DB operation")}
	}
	s := c.steps[0]
	c.steps = c.steps[1:]
	if kind != s.kind || (s.sql != "" && !strings.Contains(strings.Join(strings.Fields(query), " "), s.sql)) {
		c.t.Errorf("got %s %q; want %s containing %q", kind, query, s.kind, s.sql)
		c.steps = append([]step{s}, c.steps...)
		return step{err: errors.New("unexpected DB operation")}
	}
	if s.args != nil {
		got := make([]driver.Value, len(args))
		for i, arg := range args {
			got[i] = arg.Value
		}
		if !reflect.DeepEqual(got, s.args) {
			c.t.Errorf("%s args = %v; want %v", kind, got, s.args)
		}
	}
	if s.hook != nil {
		s.hook()
	}
	return s
}

func (*scriptConn) Close() error                        { return nil }
func (*scriptConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unexpected prepare") }
func (*scriptConn) Begin() (driver.Tx, error)           { return nil, errors.New("expected BeginTx") }
func (c *scriptConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if opts != (driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelSerializable)}) {
		c.t.Errorf("transaction options = %+v; want SERIALIZABLE read-write", opts)
	}
	return c, c.take("begin", "", nil).err
}
func (c *scriptConn) Commit() error   { return c.take("commit", "", nil).err }
func (c *scriptConn) Rollback() error { return c.take("rollback", "", nil).err }
func (c *scriptConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	s := c.take("exec", q, args)
	return s.result, s.err
}
func (c *scriptConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	s := c.take("query", q, args)
	if s.err != nil {
		return nil, s.err
	}
	cols := make([]string, len(s.row))
	for i := range cols {
		cols[i] = fmt.Sprint(i)
	}
	return &scriptRows{cols: cols, row: s.row}, nil
}

type scriptRows struct {
	cols []string
	row  []driver.Value
}

func (r *scriptRows) Columns() []string { return r.cols }
func (*scriptRows) Close() error        { return nil }
func (r *scriptRows) Next(dst []driver.Value) error {
	if r.row == nil {
		return io.EOF
	}
	copy(dst, r.row)
	r.row = nil
	return nil
}

type scriptPool chan *scriptConn

func (p scriptPool) Connect(context.Context) (driver.Conn, error) {
	select {
	case conn := <-p:
		return conn, nil
	default:
		return nil, errors.New("unexpected additional connection")
	}
}
func (scriptPool) Driver() driver.Driver { return nil }

func testRepo(t *testing.T, steps ...step) *Repository {
	t.Helper()
	return testRepoWithConnections(t, steps)
}

func testRepoWithConnections(t *testing.T, scripts ...[]step) *Repository {
	t.Helper()
	pool := make(scriptPool, len(scripts))
	conns := make([]*scriptConn, 0, len(scripts))
	for _, steps := range scripts {
		conn := &scriptConn{t: t, steps: steps}
		conns = append(conns, conn)
		pool <- conn
	}
	db := sql.OpenDB(pool)
	db.SetMaxOpenConns(len(scripts))
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
		for _, conn := range conns {
			if len(conn.steps) != 0 {
				t.Errorf("unexecuted DB steps: %v", conn.steps)
			}
		}
	})
	return New(db)
}

func TestTransactReturnsOnlyAfterCommitAndNeverRetriesCallback(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		commitErr, wantError error
	}{
		{name: "success"},
		{name: "commit failure", commitErr: errors.New("private driver error"), wantError: enrollment.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called, committed := 0, false
			r := testRepo(t, step{kind: "begin"}, step{kind: "commit", err: tc.commitErr, hook: func() {
				if called != 1 {
					t.Errorf("commit started after %d calls", called)
				}
				committed = true
			}})
			err := r.Transact(t.Context(), func(enrollment.Tx) error { called++; return nil })
			if err != tc.wantError || called != 1 || !committed {
				t.Fatalf("err=%v, called=%d, committed=%v", err, called, committed)
			}
		})
	}
}

func TestTransactRollsBackAndReturnsExactCallbackError(t *testing.T) {
	r := testRepo(t, step{kind: "begin"}, step{kind: "rollback", err: errors.New("private rollback failure")})
	want := fmt.Errorf("opaque owner decision: %w", enrollment.ErrScopeDenied)
	if got := r.Transact(t.Context(), func(enrollment.Tx) error { return want }); got != want {
		t.Fatalf("got %v; must preserve callback error identity", got)
	}
}

const (
	fixtureNode        = "d0000000-0000-4000-8000-000000000003"
	fixtureIncarnation = "d0000000-0000-4000-8000-000000000009"
	fixtureInvite      = "row-01"
)

var fixtureExpiry = time.Date(2026, 12, 1, 1, 2, 3, 123456789, time.UTC)

type pgState string

func (s pgState) SQLState() string { return string(s) }
func (pgState) Error() string      { return "private driver diagnostic" }

func evidence(id, fingerprint string) enrollment.EnrollmentEvidence {
	return enrollment.EnrollmentEvidence{
		TLS: enrollment.TLSEvidence{Attempt: "test-attempt", VerifiedServer: true},
		CSR: enrollment.CSREvidence{Attempt: "test-attempt", Verified: true, Identity: enrollment.Identity{
			NodeID: fixtureNode, Fingerprint: fingerprint, Incarnation: fixtureIncarnation, Generation: "0",
		}},
		Proof: enrollment.InviteEvidence{Attempt: "test-attempt", InviteID: id, Verified: true},
	}
}

func inviteRead(id string) step {
	return step{kind: "query", sql: "FROM fleet_core.agent WHERE id = $1 FOR UPDATE", args: []driver.Value{id}, row: []driver.Value{fixtureNode, fixtureExpiry.Truncate(time.Microsecond), int64(789), false, false}}
}

func nodeLock() step {
	return step{kind: "exec", sql: "SELECT pg_catalog.pg_advisory_xact_lock(", args: []driver.Value{fixtureNode}}
}

func nodeRead(row ...driver.Value) step {
	return step{kind: "query", sql: "FROM fleet_core.node WHERE id = $1::text::uuid FOR UPDATE", args: []driver.Value{fixtureNode}, row: row}
}

func TestEnrollmentWriteAndCommitFailuresReturnNoReceipt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		writeCount int64
		writeErr   error
		commitErr  error
	}{
		{name: "skipped insert"},
		{name: "competing insert", writeErr: pgState("23505")},
		{name: "serialization failure", writeErr: pgState("40001")},
		{name: "deferred commit failure", writeCount: 1, commitErr: pgState("23503")},
		{name: "success", writeCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			last := step{kind: "commit", err: tc.commitErr}
			if tc.writeCount == 0 {
				last.kind = "rollback"
			}
			r := testRepo(t, step{kind: "begin"}, inviteRead(fixtureInvite), nodeLock(), nodeRead(),
				inviteRead(fixtureInvite),
				step{kind: "exec", sql: "UPDATE fleet_core.agent SET consumed = true WHERE id = $1 AND NOT consumed AND NOT revoked", args: []driver.Value{fixtureInvite}, result: driver.RowsAffected(1)},
				nodeLock(), nodeRead(), step{kind: "exec", sql: "INSERT INTO fleet_core.node", result: driver.RowsAffected(tc.writeCount), err: tc.writeErr}, last)
			sampled := 0
			svc := enrollment.New(r, func() time.Time { sampled++; return fixtureExpiry.Add(-time.Nanosecond) })
			got, err := svc.Enroll(t.Context(), fixtureNode, evidence(fixtureInvite, "fp-fixture"))
			want, wantErr := enrollment.State{}, enrollment.ErrUnavailable
			if tc.writeCount == 1 && tc.commitErr == nil {
				want, wantErr = enrollment.State{NodeID: fixtureNode, Status: enrollment.PendingApproval, Revision: 1}, nil
			}
			if got != want || err != wantErr || sampled != 1 {
				t.Fatalf("got (%+v, %v), clock samples %d; want (%+v, %v), one sample", got, err, sampled, want, wantErr)
			}
		})
	}
}

func TestSeedInviteRejectsUnusableMetadataAndDuplicateKey(t *testing.T) {
	for _, invite := range []enrollment.Invite{
		{}, {NodeID: fixtureNode, ExpiresAt: fixtureExpiry, Consumed: true},
		{NodeID: fixtureNode, ExpiresAt: fixtureExpiry, Revoked: true},
		{NodeID: "invalid-node", ExpiresAt: fixtureExpiry},
	} {
		r := testRepo(t)
		if err := r.SeedInvite(t.Context(), fixtureInvite, invite); err != enrollment.ErrInvalidSyntax {
			t.Fatalf("malformed seed = %v; want INVALID_SYNTAX", err)
		}
	}
	invite := enrollment.Invite{NodeID: fixtureNode, ExpiresAt: fixtureExpiry}
	for _, tc := range []struct {
		name            string
		affected        int64
		sqlErr, wantErr error
	}{
		{name: "duplicate", sqlErr: pgState("23505"), wantErr: enrollment.ErrConflict},
		{name: "skipped", wantErr: enrollment.ErrUnavailable},
		{name: "successful", affected: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finish := "rollback"
			if tc.wantErr == nil {
				finish = "commit"
			}
			r := testRepo(t, step{kind: "begin"}, step{kind: "exec", sql: "INSERT INTO fleet_core.agent",
				args:   []driver.Value{fixtureInvite, fixtureNode, fixtureExpiry.Truncate(time.Microsecond), int64(789)},
				result: driver.RowsAffected(tc.affected), err: tc.sqlErr}, step{kind: finish})
			if err := r.SeedInvite(t.Context(), fixtureInvite, invite); err != tc.wantErr {
				t.Fatalf("seed got %v; want %v", err, tc.wantErr)
			}
		})
	}
}

func bindingRow(status enrollment.Status, revision string) []driver.Value {
	return []driver.Value{fixtureNode, string(status), revision, true, "fp-fixture", fixtureIncarnation, "0", "fp-fixture", fixtureIncarnation, "0"}
}

func TestApprovalPreservesEnrolledIdentityAndChecksUpdate(t *testing.T) {
	for _, count := range []int64{0, 1} {
		name, finish, want, wantErr := "skipped update", "rollback", enrollment.State{}, error(enrollment.ErrUnavailable)
		if count == 1 {
			name, finish, want, wantErr = "committed", "commit", enrollment.State{NodeID: fixtureNode, Status: enrollment.Unassigned, Revision: 2}, nil
		}
		t.Run(name, func(t *testing.T) {
			r := testRepo(t, step{kind: "begin"}, nodeLock(), nodeRead(bindingRow(enrollment.PendingApproval, "1")...),
				nodeLock(), nodeRead(bindingRow(enrollment.PendingApproval, "1")...),
				step{kind: "exec", sql: "UPDATE fleet_core.node SET status = $2, revision = $3::text::numeric, active = $4, current_fingerprint = $5, current_incarnation = $6::text::uuid, current_generation = $7 WHERE id = $1::text::uuid",
					args: []driver.Value{fixtureNode, "UNASSIGNED", "2", true, "fp-fixture", fixtureIncarnation, "0"}, result: driver.RowsAffected(count)}, step{kind: finish})
			svc := enrollment.New(r, nil)
			guard := enrollment.ApprovalGuard{Identity: evidence(fixtureInvite, "fp-fixture").CSR.Identity, Revision: 1}
			auth := enrollment.ApprovalAuthority{AllowedNodeID: fixtureNode, Role: "operator", Authenticated: true, CSRFValid: true}
			got, err := svc.Approve(t.Context(), fixtureNode, guard, auth)
			if got != want || err != wantErr {
				t.Fatalf("approve = (%+v, %v); want (%+v, %v)", got, err, want, wantErr)
			}
		})
	}
}

func TestPutNodeCannotResetRevisionOrEnrolledIdentity(t *testing.T) {
	for _, field := range []string{"revision", "enrolled identity"} {
		t.Run(field, func(t *testing.T) {
			r := testRepo(t, step{kind: "begin"}, nodeLock(), nodeRead(bindingRow(enrollment.Unassigned, "18446744073709551615")...), step{kind: "rollback"})
			ident := evidence(fixtureInvite, "fp-fixture").CSR.Identity
			n := enrollment.NodeRecord{State: enrollment.State{NodeID: fixtureNode, Status: enrollment.Unassigned, Revision: ^uint64(0)}, Enrolled: ident, Current: ident, Active: true}
			if field == "revision" {
				n.Revision = 1
			} else {
				n.Enrolled.Fingerprint = "other"
			}
			if err := r.Transact(t.Context(), func(tx enrollment.Tx) error { return tx.PutNode(n) }); err != enrollment.ErrConflict {
				t.Fatalf("replace %s got %v; want CONFLICT and no update", field, err)
			}
		})
	}
}

func TestIgnoredWriteFailureRollsBack(t *testing.T) {
	r := testRepo(t, step{kind: "begin"}, inviteRead(fixtureInvite),
		step{kind: "exec", sql: "UPDATE fleet_core.agent", result: driver.RowsAffected(0)}, step{kind: "rollback"})
	err := r.Transact(t.Context(), func(tx enrollment.Tx) error {
		if err := tx.ConsumeInvite(fixtureInvite); err != enrollment.ErrUnavailable {
			t.Errorf("skipped consume = %v; want UNAVAILABLE", err)
		}
		return nil // An incorrect callback cannot commit a partial mutation.
	})
	if err != enrollment.ErrUnavailable {
		t.Fatalf("transaction with ignored write error = %v; want UNAVAILABLE", err)
	}
}

func TestConcurrentEnrollmentReceiptWaitsForCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inCommit, release := make(chan struct{}), make(chan struct{})
		const second = "row-02"
		writeInvite := func(id string) step {
			return step{kind: "exec", sql: "UPDATE fleet_core.agent", args: []driver.Value{id}, result: driver.RowsAffected(1)}
		}
		waitForWinner := nodeLock()
		waitForWinner.hook = func() { <-release }
		r := testRepoWithConnections(t,
			[]step{{kind: "begin"}, inviteRead(fixtureInvite), nodeLock(), nodeRead(), inviteRead(fixtureInvite), writeInvite(fixtureInvite), nodeLock(), nodeRead(),
				{kind: "exec", sql: "INSERT INTO fleet_core.node", result: driver.RowsAffected(1)},
				{kind: "commit", hook: func() { close(inCommit); <-release }}},
			[]step{{kind: "begin"}, inviteRead(second), waitForWinner, nodeRead(), inviteRead(second), writeInvite(second), nodeLock(), nodeRead(),
				{kind: "exec", sql: "INSERT INTO fleet_core.node", err: pgState("40001")}, {kind: "rollback"}},
		)
		svc := enrollment.New(r, func() time.Time { return fixtureExpiry.Add(-time.Nanosecond) })
		type outcome struct {
			state enrollment.State
			err   error
		}
		start := func(id, fp string) <-chan outcome {
			result := make(chan outcome, 1)
			go func() {
				s, err := svc.Enroll(t.Context(), fixtureNode, evidence(id, fp))
				result <- outcome{s, err}
			}()
			return result
		}
		winner := start(fixtureInvite, "fp-first")
		<-inCommit
		loser := start(second, "fp-second")
		synctest.Wait()
		// Both contenders have reached the scripted commit/lock barriers.
		if len(winner) != 0 || len(loser) != 0 {
			t.Error("enrollment returned before database released the commit/lock barriers")
		}
		close(release)
		want := enrollment.State{NodeID: fixtureNode, Status: enrollment.PendingApproval, Revision: 1}
		if got := <-winner; got.state != want || got.err != nil {
			t.Fatalf("committed registration: %+v", got)
		}
		if got := <-loser; got.state != (enrollment.State{}) || got.err != enrollment.ErrUnavailable {
			t.Fatalf("losing registration returned a receipt or wrong error: %+v", got)
		}
	})
}
