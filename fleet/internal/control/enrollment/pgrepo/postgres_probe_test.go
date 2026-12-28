package pgrepo

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

// runPostgresEnrollmentProbes needs a fresh, disposable PG 17.5 database with
// the registered migrations applied and at least four pool connections. A
// parent integration test in this package supplies and owns the pool. Without
// that wrapper, these probes are only compiled, never silently run on a DSN.
func runPostgresEnrollmentProbes(t *testing.T, db *sql.DB) {
	t.Helper()
	var version, agents, nodes int
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := db.QueryRowContext(ctx, `SELECT pg_catalog.current_setting('server_version_num')::integer,
		(SELECT count(*) FROM fleet_core.agent), (SELECT count(*) FROM fleet_core.node)`).Scan(&version, &agents, &nodes); err != nil {
		t.Fatal(err)
	}
	if version != 170005 || agents != 0 || nodes != 0 {
		t.Fatal("requires a freshly migrated disposable PostgreSQL 17.5 database")
	}
	for _, tc := range []struct {
		name, nodeID, inviteA, inviteB string
		barrier, waitQuery             string
		barrierArg                     string
		sequentialLoss                 error
	}{
		{
			name: "same invite", nodeID: "d0000000-0000-4000-8000-000000000101", inviteA: "race-shared", inviteB: "race-shared",
			barrier: `SELECT id FROM fleet_core.agent WHERE id = $1 FOR UPDATE`, barrierArg: "race-shared",
			waitQuery: "%FROM fleet_core.agent WHERE id =%FOR UPDATE%", sequentialLoss: enrollment.ErrUnauthenticated,
		},
		{
			name: "distinct invites same node", nodeID: "d0000000-0000-4000-8000-000000000102", inviteA: "race-left", inviteB: "race-right",
			barrier: `SELECT pg_catalog.pg_advisory_xact_lock(300, pg_catalog.hashtext($1))`, barrierArg: "d0000000-0000-4000-8000-000000000102",
			waitQuery: "%SELECT pg_catalog.pg_advisory_xact_lock(300, pg_catalog.hashtext(%", sequentialLoss: enrollment.ErrConflict,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			r := New(db)
			probeSeed(t, ctx, r, tc.inviteA, tc.nodeID)
			if tc.inviteA != tc.inviteB {
				probeSeed(t, ctx, r, tc.inviteB, tc.nodeID)
			}
			blocker, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback()
			probeExec(t, ctx, blocker, tc.barrier, tc.barrierArg)
			svc := enrollment.New(r, func() time.Time { return fixtureExpiry.Add(-time.Nanosecond) })
			type outcome struct {
				e     enrollment.EnrollmentEvidence
				state enrollment.State
				err   error
			}
			results := make(chan outcome, 2)
			for idx, id := range []string{tc.inviteA, tc.inviteB} {
				e := evidence(id, []string{"fp-race-a", "fp-race-b"}[idx])
				e.CSR.Identity.NodeID = tc.nodeID
				go func() {
					state, err := svc.Enroll(ctx, tc.nodeID, e)
					results <- outcome{e, state, err}
				}()
			}
			waitForLockWaiters(t, ctx, db, tc.waitQuery)
			if err := blocker.Commit(); err != nil {
				t.Fatal(err)
			}
			var win, loss outcome
			winners := 0
			for range 2 {
				select {
				case got := <-results:
					if got.err != nil {
						loss = got
					} else {
						win = got
						winners++
					}
				case <-ctx.Done():
					t.Fatal("registration contenders did not finish")
				}
			}
			if winners != 1 || loss.state != (enrollment.State{}) ||
				(loss.err != tc.sequentialLoss && loss.err != enrollment.ErrUnavailable) {
				t.Fatalf("expected one receipt and one denial: wins %d, loser %+v", winners, loss)
			}
			if win.state != (enrollment.State{NodeID: tc.nodeID, Status: enrollment.PendingApproval, Revision: 1}) {
				t.Fatalf("winner receipt: %+v", win.state)
			}
			stored := readProbeNode(t, ctx, r, tc.nodeID)
			if stored.State != win.state || stored.Enrolled != win.e.CSR.Identity || stored.Current != win.e.CSR.Identity || !stored.Active {
				t.Fatalf("stored binding does not match the winner: %+v", stored)
			}
			probeInviteState(t, ctx, db, win.e.Proof.InviteID, true)
			if tc.inviteA != tc.inviteB {
				probeInviteState(t, ctx, db, loss.e.Proof.InviteID, false)
			}
			if state, err := svc.Enroll(ctx, tc.nodeID, loss.e); state != (enrollment.State{}) || err != tc.sequentialLoss {
				t.Fatalf("sequential loser: (%+v, %v); want %v", state, err, tc.sequentialLoss)
			}
			if n := readProbeNode(t, ctx, r, tc.nodeID); n != stored {
				t.Fatal("competing registration changed the winner's binding")
			}
		})
	}

	for _, tc := range []struct {
		name, nodeID, trigger, body string
	}{
		{"skipped insert", "d0000000-0000-4000-8000-000000000103", `CREATE TRIGGER enrollment_probe BEFORE INSERT ON fleet_core.node FOR EACH ROW EXECUTE FUNCTION fleet_core.enrollment_probe()`, `BEGIN RETURN NULL; END;`},
		{"deferred commit failure", "d0000000-0000-4000-8000-000000000104", `CREATE CONSTRAINT TRIGGER enrollment_probe AFTER INSERT ON fleet_core.node DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fleet_core.enrollment_probe()`, `BEGIN RAISE EXCEPTION 'fixture deferred failure' USING ERRCODE = '23514'; END;`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			r := New(db)
			id := "fault-" + tc.nodeID
			probeSeed(t, ctx, r, id, tc.nodeID)
			probeExec(t, ctx, db, `CREATE FUNCTION fleet_core.enrollment_probe() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $f$ `+tc.body+` $f$`)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, err := db.ExecContext(ctx, `DROP TRIGGER IF EXISTS enrollment_probe ON fleet_core.node`); err != nil {
					t.Error(err)
				}
				if _, err := db.ExecContext(ctx, `DROP FUNCTION IF EXISTS fleet_core.enrollment_probe()`); err != nil {
					t.Error(err)
				}
			})
			probeExec(t, ctx, db, tc.trigger)
			e := evidence(id, "fp-fault")
			e.CSR.Identity.NodeID = tc.nodeID
			svc := enrollment.New(r, func() time.Time { return fixtureExpiry.Add(-time.Nanosecond) })
			if got, err := svc.Enroll(ctx, tc.nodeID, e); got != (enrollment.State{}) || err != enrollment.ErrUnavailable {
				t.Fatalf("failed enrollment = (%+v, %v); want no receipt and UNAVAILABLE", got, err)
			}
			probeInviteState(t, ctx, db, id, false)
			var found bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM fleet_core.node WHERE id = $1::text::uuid)`, tc.nodeID).Scan(&found); err != nil || found {
				t.Fatalf("node found after failed transaction = %v, %v", found, err)
			}
			probeExec(t, ctx, db, `DROP TRIGGER enrollment_probe ON fleet_core.node`)
			if got, err := svc.Enroll(ctx, tc.nodeID, e); err != nil || got.Revision != 1 {
				t.Fatalf("invite unavailable after confirmed rollback: (%+v, %v)", got, err)
			}
			probeInviteState(t, ctx, db, id, true)
		})
	}

	t.Run("expiry approval and binding change", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		r := New(db)
		const nodeID = "d0000000-0000-4000-8000-000000000105"
		const id = "fence-clock"
		probeSeed(t, ctx, r, id, nodeID)
		e := evidence(id, "fp-fence")
		ident := e.CSR.Identity
		ident.NodeID = nodeID
		e.CSR.Identity = ident
		now := fixtureExpiry
		svc := enrollment.New(r, func() time.Time { return now })
		if got, err := svc.Enroll(ctx, nodeID, e); got != (enrollment.State{}) || err != enrollment.ErrUnauthenticated {
			t.Fatalf("enroll exactly at expiry = (%+v, %v)", got, err)
		}
		probeInviteState(t, ctx, db, id, false)
		now = now.Add(-time.Nanosecond)
		if _, err := svc.Enroll(ctx, nodeID, e); err != nil {
			t.Fatalf("enroll one ns before expiry: %v", err)
		}
		guard := enrollment.ApprovalGuard{Identity: ident, Revision: 1}
		auth := enrollment.ApprovalAuthority{AllowedNodeID: nodeID, Role: "operator", Authenticated: true, CSRFValid: true}
		if state, err := svc.Approve(ctx, nodeID, guard, auth); state != (enrollment.State{NodeID: nodeID, Status: enrollment.Unassigned, Revision: 2}) || err != nil {
			t.Fatalf("approval: (%+v, %v)", state, err)
		}
		change := func(apply func(*enrollment.NodeRecord)) enrollment.NodeRecord {
			t.Helper()
			var newNode enrollment.NodeRecord
			if err := r.Transact(ctx, func(tx enrollment.Tx) error {
				n, found, err := tx.Node(nodeID)
				if err != nil {
					return err
				}
				if !found {
					return errors.New("node absent")
				}
				apply(&n)
				newNode = n
				return tx.PutNode(n)
			}); err != nil {
				t.Fatal(err)
			}
			if n := readProbeNode(t, ctx, r, nodeID); n != newNode || n.Enrolled != ident {
				t.Fatalf("binding not preserved exactly: %+v", n)
			}
			return newNode
		}
		offer := enrollment.CapabilityOffer{ProtocolVersions: []string{"1"}}
		report := func(i enrollment.Identity, want error) {
			t.Helper()
			_, err := svc.Agent(ctx, enrollment.ReportNeutralCapability, enrollment.AgentTarget{NodeID: nodeID}, enrollment.PeerEvidence{Identity: i, VerifiedMTLS: true}, offer)
			if err != want {
				t.Fatalf("capability report: %v, want %v", err, want)
			}
		}
		report(ident, nil)
		n := change(func(n *enrollment.NodeRecord) {
			n.Current.Incarnation = "d0000000-0000-4000-8000-000000000106"
			n.Current.Generation = "184467440737095516160"
		})
		report(ident, enrollment.ErrStaleRevision)
		report(n.Current, nil)
		change(func(n *enrollment.NodeRecord) { n.Active = false })
		report(n.Current, enrollment.ErrUnauthenticated)
	})
}

func probeSeed(t *testing.T, ctx context.Context, r *Repository, id, nodeID string) {
	t.Helper()
	if err := r.SeedInvite(ctx, id, enrollment.Invite{NodeID: nodeID, ExpiresAt: fixtureExpiry}); err != nil {
		t.Fatal(err)
	}
}

func probeExec(t *testing.T, ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, query string, args ...any) {
	t.Helper()
	if _, err := q.ExecContext(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

func probeInviteState(t *testing.T, ctx context.Context, db *sql.DB, id string, consumed bool) {
	t.Helper()
	var got bool
	if err := db.QueryRowContext(ctx, `SELECT consumed FROM fleet_core.agent WHERE id = $1`, id).Scan(&got); err != nil || got != consumed {
		t.Fatalf("fixture invite %s: consumed=%v, err=%v; want consumed=%v", id, got, err, consumed)
	}
}

func readProbeNode(t *testing.T, ctx context.Context, r *Repository, nodeID string) enrollment.NodeRecord {
	t.Helper()
	var n enrollment.NodeRecord
	var found bool
	if err := r.Transact(ctx, func(tx enrollment.Tx) error {
		var err error
		n, found, err = tx.Node(nodeID)
		return err
	}); err != nil || !found {
		t.Fatalf("read durable node: found=%v err=%v", found, err)
	}
	return n
}

func waitForLockWaiters(t *testing.T, ctx context.Context, db *sql.DB, queryPattern string) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_stat_activity
			WHERE datname = pg_catalog.current_database() AND pid <> pg_catalog.pg_backend_pid()
			AND wait_event_type = 'Lock' AND query LIKE $1`, queryPattern).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 2 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("expected two blocked transactions, observed %d", n)
		case <-tick.C:
		}
	}
}
