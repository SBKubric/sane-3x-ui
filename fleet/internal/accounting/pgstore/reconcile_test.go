package pgstore_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
)

func retiredScope() pgstore.ReconciliationScope {
	return pgstore.ReconciliationScope{
		Subscription: finiteSub, GrantID: usageGrant, Epoch: 3,
		Issuer: accounting.Issuer{
			Chain: "ce000000-0000-4000-8000-000000000021", Node: "ce000000-0000-4000-8000-000000000022",
			Assignment: "ce000000-0000-4000-8000-000000000023", Generation: 7,
			Incarnation: "ce000000-0000-4000-8000-000000000024",
		},
	}
}

const mutationSQL = `SELECT fleet_accounting.reconcile_grant(
	$1, $2, $3, $4, $5, $6, $7, $8, $9,
	pg_catalog.convert_from(pg_catalog.decode(pg_catalog.substr($10::text,2),'hex'),'UTF8'), $11, $12)`

func checkReconcileStatement(t *testing.T, query string, args []driver.NamedValue, wantSQL string, want ...driver.Value) {
	t.Helper()
	if strings.Join(strings.Fields(query), " ") != strings.Join(strings.Fields(wantSQL), " ") || len(args) != len(want) {
		t.Errorf("unexpected statement or argument count (%d)", len(args))
		return
	}
	for i, v := range want {
		if args[i].Ordinal != i+1 || args[i].Name != "" || args[i].Value != v {
			t.Errorf("unexpected binding at position %d", i+1)
		}
	}
}

func TestReconcileOutcomes(t *testing.T) {
	scope := retiredScope()
	i := scope.Issuer
	for _, tc := range []struct {
		name   string
		result driver.Value
		want   error
	}{
		{"success", "ok", nil},
		{"foreign", "scope", accounting.ErrScope},
		{"fence", "stale", accounting.ErrStale},
		{"shape", "invalid", accounting.ErrInvalid},
		{"state", "conflict", accounting.ErrConflict},
		{"range", "range", accounting.ErrOverflow},
		{"claim-only outcome", "idempotency", accounting.ErrUnavailable},
		{"unknown", "OK", accounting.ErrUnavailable},
		{"empty", "", accounting.ErrUnavailable},
		{"null", nil, accounting.ErrUnavailable},
		{"no row", "ok", accounting.ErrUnavailable},
		{"late failure", "ok", accounting.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := storeWithStatement(t, func(query string, args []driver.NamedValue) driver.Rows {
				calls++
				checkReconcileStatement(t, query, args, mutationSQL, "reconcile", scope.Subscription, scope.GrantID,
					int64(3), i.Chain, i.Node, i.Assignment, int64(7), i.Incarnation, "x", int64(0), int64(0))
				rows := &statementRows{values: []driver.Value{tc.result}, read: tc.name == "no row"}
				if tc.name == "late failure" {
					rows.closeErr = errors.New("private driver error")
				}
				return rows
			})
			if err := s.Reconcile(t.Context(), scope); err != tc.want || calls != 1 {
				t.Fatalf("want %v in one statement; error matched: %t, calls: %d", tc.want, err == tc.want, calls)
			}
		})
	}
}

// A pool-level query may transparently repeat a statement on ErrBadConn.
// A reconciliation call must never issue a second mutation.
type lostReply struct {
	statementConn
	calls int
}

func (c *lostReply) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *lostReply) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.calls++
	return nil, driver.ErrBadConn
}

func TestReconcileConnectionLoss(t *testing.T) {
	c := &lostReply{}
	db := sql.OpenDB(c)
	t.Cleanup(func() { _ = db.Close() })
	if err := pgstore.New(db).Reconcile(t.Context(), retiredScope()); err != accounting.ErrUnavailable || c.calls != 1 {
		t.Fatalf("expected unavailable after exactly one attempt, got %d attempts", c.calls)
	}
}

func terminalProof(scope pgstore.ReconciliationScope) accounting.StopEvidence {
	return accounting.StopEvidence{GrantID: scope.GrantID, Issuer: scope.Issuer, Epoch: scope.Epoch, Ref: " W'é\t"}
}

func TestReconcileProofBinding(t *testing.T) {
	scope := retiredScope()
	i := scope.Issuer
	proof := terminalProof(scope)
	cp := accounting.FinalCheckpoint{StopEvidence: proof, Cursor: 5, Consumed: 14}
	cp.Ref = " W'e\u0301\t"
	calls := 0
	s := storeWithStatement(t, func(query string, args []driver.NamedValue) driver.Rows {
		calls++
		op, token, cursor, consumed := "stop", "x205727c3a909", int64(0), int64(0)
		if calls == 2 {
			op, token, cursor, consumed = "checkpoint", "x20572765cc8109", 5, 14
		}
		checkReconcileStatement(t, query, args, mutationSQL, op, scope.Subscription, scope.GrantID,
			int64(3), i.Chain, i.Node, i.Assignment, int64(7), i.Incarnation, token, cursor, consumed)
		return &statementRows{values: []driver.Value{"ok"}}
	})
	if err := s.RecordStop(t.Context(), scope, proof); err != nil || calls != 1 {
		t.Fatalf("expected one successful stop, calls: %d", calls)
	}
	if err := s.RecordFinalCheckpoint(t.Context(), scope, cp); err != nil || calls != 2 {
		t.Fatalf("expected one checkpoint statement, total calls: %d", calls)
	}
}

func TestReconcileScopePreflight(t *testing.T) {
	calls := 0
	s := storeWithStatement(t, func(string, []driver.NamedValue) driver.Rows {
		calls++
		return &statementRows{values: []driver.Value{"ok"}}
	})
	for _, tc := range []struct {
		name   string
		change func(*pgstore.ReconciliationScope)
		want   error
	}{
		{"subscription", func(a *pgstore.ReconciliationScope) { a.Subscription = "" }, accounting.ErrScope},
		{"grant", func(a *pgstore.ReconciliationScope) { a.GrantID = strings.ToUpper(a.GrantID) }, accounting.ErrScope},
		{"chain", func(a *pgstore.ReconciliationScope) { a.Issuer.Chain = "bad" }, accounting.ErrScope},
		{"node", func(a *pgstore.ReconciliationScope) { a.Issuer.Node = "bad" }, accounting.ErrScope},
		{"assignment", func(a *pgstore.ReconciliationScope) { a.Issuer.Assignment = "bad" }, accounting.ErrScope},
		{"incarnation", func(a *pgstore.ReconciliationScope) { a.Issuer.Incarnation = "bad" }, accounting.ErrScope},
		{"generation", func(a *pgstore.ReconciliationScope) { a.Issuer.Generation = math.MaxInt64 + 1 }, accounting.ErrOverflow},
		{"epoch", func(a *pgstore.ReconciliationScope) { a.Epoch = math.MaxInt64 + 1 }, accounting.ErrOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := retiredScope()
			tc.change(&scope)
			before := calls
			if s.Reconcile(t.Context(), scope) != tc.want || calls != before {
				t.Fatalf("expected %v", tc.want)
			}
		})
	}
}

func TestReconcileProofPreflight(t *testing.T) {
	scope := retiredScope()
	for _, tc := range []struct {
		name   string
		change func(*accounting.FinalCheckpoint)
		want   error
	}{
		{"grant and fence", func(c *accounting.FinalCheckpoint) { c.GrantID = unlimitedSub; c.Issuer.Generation++ }, accounting.ErrScope},
		{"chain", func(c *accounting.FinalCheckpoint) { c.Issuer.Chain = unlimitedSub }, accounting.ErrScope},
		{"node", func(c *accounting.FinalCheckpoint) { c.Issuer.Node = unlimitedSub }, accounting.ErrScope},
		{"empty", func(c *accounting.FinalCheckpoint) { c.Ref = "" }, accounting.ErrInvalid},
		{"NUL", func(c *accounting.FinalCheckpoint) { c.Ref = "a\x00b" }, accounting.ErrInvalid},
		{"encoding", func(c *accounting.FinalCheckpoint) { c.Ref = "\xff" }, accounting.ErrInvalid},
		{"assignment syntax", func(c *accounting.FinalCheckpoint) { c.Issuer.Assignment = "bad" }, accounting.ErrInvalid},
		{"incarnation syntax", func(c *accounting.FinalCheckpoint) { c.Issuer.Incarnation = "bad" }, accounting.ErrInvalid},
		{"generation", func(c *accounting.FinalCheckpoint) { c.Issuer.Generation = math.MaxInt64 + 1 }, accounting.ErrOverflow},
		{"epoch", func(c *accounting.FinalCheckpoint) { c.Epoch = math.MaxInt64 + 1 }, accounting.ErrOverflow},
		{"cursor", func(c *accounting.FinalCheckpoint) { c.Cursor = math.MaxInt64 + 1 }, accounting.ErrOverflow},
		{"consumed", func(c *accounting.FinalCheckpoint) { c.Consumed = math.MaxInt64 + 1 }, accounting.ErrOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := accounting.FinalCheckpoint{StopEvidence: terminalProof(scope)}
			tc.change(&cp)
			calls := 0
			s := storeWithStatement(t, func(string, []driver.NamedValue) driver.Rows {
				calls++
				return &statementRows{values: []driver.Value{"ok"}}
			})
			if s.RecordFinalCheckpoint(t.Context(), scope, cp) != tc.want || calls != 0 {
				t.Fatalf("expected %v before storage, calls: %d", tc.want, calls)
			}
		})
	}
}

func TestReconcileScopeBeforeStale(t *testing.T) {
	const probe = `SELECT CASE WHEN EXISTS (
		SELECT 1 FROM fleet_accounting.byte_grant
		WHERE (id, subscription_id, chain_id, node_id) = ($1, $2, $3, $4)
	) THEN 'stale' ELSE 'scope' END`
	scope := retiredScope()
	for _, tc := range []struct {
		name    string
		change  func(*accounting.StopEvidence)
		outcome string
		want    error
	}{
		{"missing or foreign and stale", func(p *accounting.StopEvidence) { p.Issuer.Generation++ }, "scope", accounting.ErrScope},
		{"generation", func(p *accounting.StopEvidence) { p.Issuer.Generation++ }, "stale", accounting.ErrStale},
		{"assignment", func(p *accounting.StopEvidence) { p.Issuer.Assignment = unlimitedSub }, "stale", accounting.ErrStale},
		{"incarnation", func(p *accounting.StopEvidence) { p.Issuer.Incarnation = unlimitedSub }, "stale", accounting.ErrStale},
		{"epoch", func(p *accounting.StopEvidence) { p.Epoch++ }, "stale", accounting.ErrStale},
		{"probe cannot succeed", func(p *accounting.StopEvidence) { p.Epoch++ }, "ok", accounting.ErrUnavailable},
		{"unknown probe result", func(p *accounting.StopEvidence) { p.Epoch++ }, "conflict", accounting.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := terminalProof(scope)
			tc.change(&proof)
			calls := 0
			s := storeWithStatement(t, func(query string, args []driver.NamedValue) driver.Rows {
				calls++
				checkReconcileStatement(t, query, args, probe, scope.GrantID, scope.Subscription, scope.Issuer.Chain, scope.Issuer.Node)
				return &statementRows{values: []driver.Value{tc.outcome}}
			})
			if s.RecordStop(t.Context(), scope, proof) != tc.want || calls != 1 {
				t.Fatalf("stop: expected %v after one lookup, calls: %d", tc.want, calls)
			}
			cp := accounting.FinalCheckpoint{StopEvidence: proof}
			if s.RecordFinalCheckpoint(t.Context(), scope, cp) != tc.want || calls != 2 {
				t.Fatalf("checkpoint: expected %v after one lookup, total calls: %d", tc.want, calls)
			}
		})
	}
}

func TestReconcileUnavailable(t *testing.T) {
	scope := retiredScope()
	for _, s := range []*pgstore.Store{nil, pgstore.New(nil)} {
		if s.Reconcile(t.Context(), scope) != accounting.ErrUnavailable {
			t.Fatal("nil store or pool must fail closed")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := storeWithStatement(t, func(string, []driver.NamedValue) driver.Rows {
		t.Error("canceled operation reached storage")
		return &statementRows{values: []driver.Value{"ok"}}
	})
	if s.RecordStop(ctx, scope, terminalProof(scope)) != context.Canceled {
		t.Fatal("expected cancellation")
	}
}

// A first row alone is not a completed, unambiguous scalar result.
type incompleteOutcome struct {
	statementRows
	trailingErr error
}

func (r *incompleteOutcome) Next(dest []driver.Value) error {
	if r.read {
		if r.trailingErr != nil {
			return r.trailingErr
		}
		r.trailingErr = io.EOF
	}
	r.read = true
	dest[0] = "ok"
	return nil
}

func TestReconcileRequiresSingleCompletedResult(t *testing.T) {
	for _, err := range []error{nil, errors.New("private read error")} {
		s := storeWithStatement(t, func(string, []driver.NamedValue) driver.Rows {
			return &incompleteOutcome{statementRows: statementRows{values: []driver.Value{"ok"}}, trailingErr: err}
		})
		if s.Reconcile(t.Context(), retiredScope()) != accounting.ErrUnavailable {
			t.Errorf("unexpected result accepted (trailing error: %t)", err != nil)
		}
	}
}
