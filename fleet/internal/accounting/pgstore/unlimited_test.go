package pgstore_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
)

const (
	unlimitedSub = "ce000000-0000-4000-8000-000000000011"
	finiteSub    = "ce000000-0000-4000-8000-000000000012"
	usageGrant   = "ce000000-0000-4000-8000-000000000013"
)

func TestOpenUnlimitedUsesOwnerSeedWithoutInventingQuota(t *testing.T) {
	calls := 0
	s := storeWithStatement(t, func(query string, args []driver.NamedValue) driver.Rows {
		calls++
		if query != `SELECT fleet_accounting.open_unlimited_ledger($1, $2, $3)` ||
			!reflect.DeepEqual(args, []driver.NamedValue{{Ordinal: 1, Value: unlimitedSub}, {Ordinal: 2, Value: int64(3)}, {Ordinal: 3, Value: int64(7)}}) {
			t.Errorf("unexpected seed: %s %v", query, args)
		}
		return &statementRows{values: []driver.Value{"ok"}}
	})
	if err := s.OpenUnlimited(t.Context(), "not-a-uuid", 3, 7); err != accounting.ErrInvalid {
		t.Fatalf("bad subscription: %v", err)
	}
	if err := s.OpenUnlimited(t.Context(), unlimitedSub, 3, math.MaxInt64+1); err != accounting.ErrOverflow {
		t.Fatalf("bad baseline: %v", err)
	}
	if calls != 0 {
		t.Fatalf("invalid seed reached storage: %d calls", calls)
	}
	if err := s.OpenUnlimited(t.Context(), unlimitedSub, 3, 7); err != nil || calls != 1 {
		t.Fatalf("valid seed: %v (%d calls)", err, calls)
	}
}

func TestMixedUsageUsesOneStatementAndOnlyReturnsCompletedAck(t *testing.T) {
	scope := pgstore.UsageScope{
		Issuer: accounting.Issuer{Chain: unlimitedSub, Node: finiteSub, Assignment: usageGrant, Incarnation: unlimitedSub, Generation: 7},
		Bindings: map[string]pgstore.UsageBinding{
			"unlimited\x00µ": {Subscription: unlimitedSub, Epochs: []uint64{3}, UnlimitedEpochs: []uint64{3}},
			"finite":         {Subscription: finiteSub, Epochs: []uint64{4}},
		},
	}
	batch := accounting.Batch{Incarnation: unlimitedSub, FirstSeq: 5, Events: []accounting.Event{
		{Seq: 5, Subscription: unlimitedSub, LocalCredential: "unlimited\x00µ", Epoch: 3, Up: 1, Down: 2, ObservedAt: time.Unix(0, 100)},
		{Seq: 6, Subscription: finiteSub, LocalCredential: "finite", Epoch: 4, GrantID: usageGrant, Up: 2, Down: 1, ObservedAt: time.Unix(0, 101)},
	}}
	for _, tc := range []struct {
		name     string
		outcome  string
		ack      driver.Value
		closeErr error
		wantAck  uint64
		wantErr  error
	}{
		{name: "older prefix receives current watermark", outcome: "ok", ack: int64(8), wantAck: 8},
		{name: "low watermark", outcome: "ok", ack: int64(5), wantErr: accounting.ErrUnavailable},
		{name: "missing watermark", outcome: "ok", wantErr: accounting.ErrUnavailable},
		{name: "rejection cannot issue an ACK", outcome: "conflict", ack: int64(8), wantErr: accounting.ErrConflict},
		{name: "late error suppresses ACK", outcome: "ok", ack: int64(8), closeErr: errors.New("fixture connection lost"), wantErr: accounting.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := storeWithStatement(t, func(query string, args []driver.NamedValue) driver.Rows {
				calls++
				if !strings.Contains(query, `FROM fleet_accounting.apply_usage(`) || len(args) != 7 {
					t.Fatalf("expected the same stream transaction, got %s (%d arguments)", query, len(args))
				}
				want := []driver.Value{scope.Issuer.Chain, scope.Issuer.Node, scope.Issuer.Assignment, int64(7), batch.Incarnation, int64(5)}
				for i, v := range want {
					if args[i].Value != v {
						t.Fatalf("argument %d = %v; want %v", i+1, args[i].Value, v)
					}
				}
				payload, err := hex.DecodeString(args[6].Value.(string))
				if err != nil {
					t.Fatal(err)
				}
				var events []map[string]json.RawMessage
				if err := json.Unmarshal(payload, &events); err != nil || len(events) != 2 {
					t.Fatalf("mixed payload: %v (%d events)", err, len(events))
				}
				if _, present := events[0]["grant_id"]; present || string(events[1]["grant_id"]) != `"`+usageGrant+`"` {
					t.Fatalf("grant fields were not projected by mode: %s", payload)
				}
				if string(events[0]["seq"]) != "5" || string(events[1]["seq"]) != "6" {
					t.Fatalf("event order changed: %s", payload)
				}
				return &statementRows{values: []driver.Value{tc.outcome, tc.ack}, closeErr: tc.closeErr}
			})
			if ack, err := s.ApplyUsage(t.Context(), scope, batch); ack != tc.wantAck || err != tc.wantErr || calls != 1 {
				t.Fatalf("ApplyUsage = (%d, %v) in %d calls; want (%d, %v) in 1", ack, err, calls, tc.wantAck, tc.wantErr)
			}
		})
	}
}

// Only the statement transport is doubled; the PostgreSQL contract tests in
// testdata exercise actual SQL state, rollback and replay.
type statementConnector struct {
	query func(string, []driver.NamedValue) driver.Rows
}

func storeWithStatement(t *testing.T, query func(string, []driver.NamedValue) driver.Rows) *pgstore.Store {
	t.Helper()
	db := sql.OpenDB(statementConnector{query: query})
	t.Cleanup(func() { _ = db.Close() })
	return pgstore.New(db)
}

func (c statementConnector) Connect(context.Context) (driver.Conn, error) {
	return statementConn{c}, nil
}
func (statementConnector) Driver() driver.Driver { return nil }

type statementConn struct{ statementConnector }

func (c statementConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.query(query, args), nil
}
func (statementConn) Close() error                        { return nil }
func (statementConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (statementConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }

type statementRows struct {
	values   []driver.Value
	read     bool
	closeErr error
}

func (r *statementRows) Columns() []string { return []string{"outcome", "ack_seq"}[:len(r.values)] }
func (r *statementRows) Close() error      { return r.closeErr }
func (r *statementRows) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	copy(dest, r.values)
	return nil
}
