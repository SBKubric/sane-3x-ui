package migrations

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// Exercise a real 0202 writer before applying the next registered migration.
// Each call to pg.must uses a new session, including after a failed upgrade.
func checkReconcileUpgrade(t *testing.T, pg postgresTest, plan []Migration, script string) {
	t.Helper()
	if len(plan) < 6 || plan[5].Version != 202 {
		t.Fatal("missing 0202 predecessor")
	}
	db := pg.createDB(t, "fleet_upgrade_reconcile")
	previous := fixtureScript(t, plan[:6]...)
	pg.must(t, db, previous)
	const seed = `SELECT fleet_accounting.open_ledger('e7000000-0000-4000-8000-000000000001', 8, 100, 0);`
	const claim = `SELECT outcome, grant_id, granted, start_ns, end_ns FROM fleet_accounting.claim_bytes(
    'e7000000-0000-4000-8000-000000000001', 'e7000000-0000-4000-8000-000000000002',
    'e7000000-0000-4000-8000-000000000003', 'e7000000-0000-4000-8000-000000000004', 1,
    'e7000000-0000-4000-8000-000000000005', 'e7000000-0000-4000-8000-000000000006',
    8, 40, 8, 100, true, -1, 1000);`
	const report = `SELECT * FROM fleet_accounting.apply_usage(
    'e7000000-0000-4000-8000-000000000002', 'e7000000-0000-4000-8000-000000000003',
    'e7000000-0000-4000-8000-000000000004', 1, 'e7000000-0000-4000-8000-000000000005', 1,
    (SELECT jsonb_build_array(jsonb_build_object('seq',1,'subscription_id',subscription_id,
        'local_id','YQ==','epoch',epoch,'grant_id',id,'up_bytes',7,'down_bytes',3,'observed_at_ns',1001))
     FROM fleet_accounting.byte_grant));`
	const balance = `SELECT quota,spent,reserved,ledger.quarantined,used,byte_grant.quarantined,
    (SELECT count(*) FROM fleet_accounting.usage_event), (SELECT ack_seq FROM fleet_accounting.usage_cursor)
    FROM fleet_accounting.ledger CROSS JOIN fleet_accounting.byte_grant;`
	const history = `SELECT version, encode(sha256,'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
	const installed = `SELECT to_regprocedure('fleet_accounting.reconcile_grant(text,uuid,uuid,bigint,uuid,uuid,uuid,bigint,uuid,text,bigint,bigint)') IS NOT NULL;`
	if got := pg.must(t, db, seed); got != "ok" {
		t.Fatalf("seed: %s", got)
	}
	receipt := pg.must(t, db, claim)
	if !strings.HasPrefix(receipt, "ok|") || !strings.Contains(receipt, "|40|1000|") {
		t.Fatalf("unexpected 0202 claim: %s", receipt)
	}
	if got := pg.must(t, db, report); got != "ok|1" {
		t.Fatalf("initial 0202 event: %s", got)
	}
	checkStored := func() {
		t.Helper()
		if got := pg.must(t, db, balance); got != "100|10|30|0|10|f|1|1" {
			t.Fatalf("unexpected stored usage: %s", got)
		}
	}
	check := func() {
		t.Helper()
		// Check before replay: a lost event and cursor could otherwise be
		// silently recreated by the very retry intended to prove durability.
		checkStored()
		if pg.must(t, db, claim) != receipt || pg.must(t, db, report) != "ok|1" {
			t.Fatal("claim or event replay changed its receipt")
		}
		checkStored()
	}
	check()
	before := pg.must(t, db, history)
	if len(plan) != 7 || plan[6].Version != 203 {
		t.Fatal("populated 0202 database ready, but 0203 is not registered")
	}
	broken := append([]Migration(nil), plan...)
	broken[6].SQL += "\nSELECT 1 / 0;"
	pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
	if pg.must(t, db, history) != before || pg.must(t, db, installed) != "f" {
		t.Fatal("failed 0203 changed migration history or installed the new function")
	}
	check()
	pg.must(t, db, script)
	after := pg.must(t, db, history)
	added, ok := strings.CutPrefix(after, before+"\n")
	if !ok || strings.Contains(added, "\n") || !strings.HasPrefix(added, fmt.Sprintf("203|%x|", sha256.Sum256([]byte(plan[6].SQL)))) || pg.must(t, db, installed) != "t" {
		t.Fatal("expected the reconciliation function and exactly one new 0203 history row")
	}
	check()
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 203")
	pg.must(t, db, script)
	if pg.must(t, db, history) != after {
		t.Fatal("downgrade or repeat changed migration history")
	}
	check()
}
