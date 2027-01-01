package migrations

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// Exercise the 0004 -> 0005 upgrade (one subscription per account) on two
// separate disposable databases: a populated one that upgrades, and one that
// already holds two subscriptions for one account and must be refused.
// plan and script are the full current registration. Failures report only fixed
// labels; no row values, identifiers or raw SQL are printed.
func checkSingleUpgrade(t *testing.T, rawPG postgresTest, plan []Migration, script string) {
	t.Helper()
	pg := usageDB{rawPG}
	var versions []string
	for _, m := range plan {
		versions = append(versions, fmt.Sprint(m.Version))
	}
	if strings.Join(versions, ",") != "1,2,3,4,5,200,201,202,203,300,301" {
		t.Fatal("unexpected registered order")
	}
	// Fresh backing array: never alias or mutate the caller's plan.
	prior := append(append([]Migration(nil), plan[:4]...), plan[5:]...)
	if len(prior) != 10 || prior[3].Version != 4 || prior[4].Version != 200 || prior[9].Version != 301 {
		t.Fatal("bad predecessor plan")
	}
	previous := fixtureScript(t, prior...)

	const (
		owner = "d0000000-0000-4000-8000-000000000001"
		scope = "d0000000-0000-4000-8000-000000000002"
		zeroH = `decode(repeat('00',32),'hex')`
		// Whole rows of everything 0005 must not touch; the new constraint is excluded.
		state = `SELECT 'h', version::text, encode(sha256,'hex'), xmin::text, ctid::text, applied_at::text FROM fleet_core.schema_migrations WHERE version <> 5
UNION ALL SELECT 'o', md5(x::text), xmin::text, ctid::text, '', '' FROM fleet_core.operation x
UNION ALL SELECT 'a', md5(x::text), xmin::text, ctid::text, '', '' FROM fleet_core.audit x
UNION ALL SELECT 'b', md5(x::text), xmin::text, ctid::text, '', '' FROM fleet_core.outbox x
UNION ALL SELECT 'l', md5(x::text), xmin::text, ctid::text, '', '' FROM fleet_accounting.ledger x
UNION ALL SELECT 'c', md5(x::text), xmin::text, ctid::text, '', '' FROM fleet_core.account x
UNION ALL SELECT 's', md5(x::text), xmin::text, ctid::text, '', '' FROM fleet_core.subscription x
UNION ALL SELECT 'k', md5(conname || pg_get_constraintdef(oid)), '', '', '', '' FROM pg_constraint
 WHERE conrelid IN ('fleet_core.account'::regclass, 'fleet_core.subscription'::regclass, 'fleet_core.operation'::regclass) AND conname <> 'subscription_account_id_key'
ORDER BY 1, 2, 3;`
		history = `SELECT version, encode(sha256,'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
		// Counts the new constraint on the subscription table only.
		present = `SELECT count(*) FROM pg_constraint WHERE conrelid = 'fleet_core.subscription'::regclass AND conname = 'subscription_account_id_key';`
		shape   = `SELECT conname, contype, condeferrable, condeferred, convalidated, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'fleet_core.subscription'::regclass AND conname = 'subscription_account_id_key';`
	)
	q := func(n int) string { return fmt.Sprintf("d0000000-0000-4000-8000-%012d", n) }
	acc := func(id, st string) string {
		return fmt.Sprintf(`INSERT INTO fleet_core.account (id, owner_id, display_name, state, revision) VALUES ('%s','%s','single','%s',1);`, id, owner, st)
	}
	sub := func(id, account string, revoked bool) string {
		return fmt.Sprintf(`INSERT INTO fleet_core.subscription (id, owner_id, account_id, revision, epoch, quota_bytes, expires_at_ns, enabled, revoked) VALUES ('%s','%s','%s',1,0,100,1000,true,%t);`, id, owner, account, revoked)
	}
	op := q(10)
	// One committed catalog operation paired with the first subscription, plus its audit/outbox event.
	seed := func(db string, rows ...string) {
		t.Helper()
		opIns := fmt.Sprintf(`INSERT INTO fleet_core.operation (id, owner_id, target_id, kind, idempotency_key, request_hash, revision, phase, status, result_subscription_id) VALUES ('%s','%s','%s','SUBSCRIPTION_CREATE','%s',%s,1,'COMMITTED','SUCCEEDED','%s');`, op, owner, scope, q(11), zeroH, q(20))
		ev := fmt.Sprintf(`SELECT fleet_core.record_operation_event('%s',1,'%s','COMMITTED','SUCCEEDED');`, op, owner)
		pg.must(t, db, "BEGIN;\n"+opIns+"\n"+strings.Join(rows, "\n")+"\n"+ev+"\nCOMMIT;")
	}
	ledgers := func(db string) {
		t.Helper()
		if got := pg.must(t, db, fmt.Sprintf(`SELECT fleet_accounting.open_ledger('%s', 3, 100, 30);
SELECT fleet_accounting.open_ledger('%s', 3, 50, 7);`, q(20), q(21))); got != "ok\nok" {
			t.Fatal("seed ledger failed")
		}
	}
	const wantCounts = "1|1|2|37"
	counts := `SELECT (SELECT count(*) FROM fleet_core.audit), (SELECT count(*) FROM fleet_core.outbox), (SELECT count(*) FROM fleet_accounting.ledger), (SELECT sum(spent) FROM fleet_accounting.ledger);`
	ledgerOnly := func(db string) {
		t.Helper()
		if got := pg.must(t, db, "SELECT count(*) FROM fleet_core.schema_migrations;"); got != "10" {
			t.Fatal("unexpected predecessor ledger size")
		}
	}

	// ---- Populated success database.
	db := pg.createDB(t, "fleet_upgrade_single")
	pg.must(t, db, previous)
	ledgerOnly(db)
	seed(db, acc(q(30), "ACTIVE"), acc(q(31), "RETIRED"), sub(q(20), q(30), false), sub(q(21), q(31), true))
	ledgers(db)
	if pg.must(t, db, counts) != wantCounts || pg.must(t, db, present) != "0" {
		t.Fatal("unexpected success seed")
	}
	// The predecessor really accepts a second subscription for an existing account.
	if got := pg.must(t, db, "BEGIN;\n"+sub(q(50), q(30), false)+"\nROLLBACK;"); got != "" {
		t.Fatal("predecessor rejected a second subscription")
	}
	before := pg.must(t, db, state)
	if strings.Count(before, "\n") < 20 {
		t.Fatal("snapshot too small")
	}
	priorHistory := pg.must(t, db, history)

	// Failure at the very end of 0005 leaves nothing behind.
	broken := append([]Migration(nil), plan...)
	broken[4].SQL += "\nSELECT 1 / 0;"
	pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
	if pg.must(t, db, present) != "0" || pg.must(t, db, state) != before || pg.must(t, db, history) != priorHistory {
		t.Fatal("failed 0005 left objects or changed existing state")
	}
	pg.must(t, db, previous)
	if pg.must(t, db, history) != priorHistory {
		t.Fatal("old bootstrap changed history after failed 0005")
	}

	// Clean retry.
	pg.must(t, db, script)
	if pg.must(t, db, state) != before {
		t.Fatal("upgrade rewrote existing rows or history")
	}
	if got := pg.must(t, db, `SELECT encode(sha256,'hex'), (SELECT count(*) FROM fleet_core.schema_migrations) FROM fleet_core.schema_migrations WHERE version = 5;`); got != fmt.Sprintf("%x|11", sha256.Sum256([]byte(plan[4].SQL))) {
		t.Fatal("unexpected 0005 record")
	}
	if pg.must(t, db, counts) != wantCounts {
		t.Fatal("upgrade changed audit, outbox or accounting state")
	}
	after := pg.must(t, db, history)
	if !strings.HasPrefix(after, strings.Split(priorHistory, "\n")[0]) || strings.Count(after, "\n") != 10 {
		t.Fatal("unexpected history shape")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 5")
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || pg.must(t, db, state) != before {
		t.Fatal("downgrade refusal or repeat changed state")
	}

	// Exact constraint: named, unique on account_id, validated, not deferrable.
	if got := pg.must(t, db, shape); got != "subscription_account_id_key|u|f|f|t|UNIQUE (account_id)" {
		t.Fatal("unexpected unique constraint shape")
	}
	if pg.must(t, db, present) != "1" {
		t.Fatal("constraint missing or duplicated")
	}
	const uq = `duplicate key value violates unique constraint "subscription_account_id_key"`
	for _, c := range []struct{ name, sql string }{
		{"second on active account", sub(q(51), q(30), false)},
		{"second revoked on active account", sub(q(52), q(30), true)},
		{"second on retired account", sub(q(53), q(31), false)},
		{"second revoked on retired account", sub(q(54), q(31), true)},
		{"deferral attempt", "BEGIN;\nSET CONSTRAINTS ALL DEFERRED;\n" + acc(q(32), "ACTIVE") + "\n" + sub(q(55), q(32), false) + "\n" + sub(q(56), q(32), false) + "\nROLLBACK;"},
	} {
		if _, err := pg.query(db, c.sql); err == nil {
			t.Errorf("%s: statement succeeded", c.name)
		} else if !strings.Contains(err.Error(), uq) {
			t.Errorf("%s: wrong cause: %s", c.name, usageErrorLine(err))
		}
	}
	// Independent positive control: a different account takes its single subscription.
	if got := pg.must(t, db, "BEGIN;\n"+acc(q(32), "ACTIVE")+"\n"+sub(q(55), q(32), false)+"\nROLLBACK;"); got != "" {
		t.Fatal("different-account positive control failed")
	}
	if pg.must(t, db, state) != before || pg.must(t, db, counts) != wantCounts {
		t.Fatal("rejections changed state")
	}

	// ---- Separate duplicate predecessor database: two subscriptions, one account.
	dup := pg.createDB(t, "fleet_upgrade_single_dup")
	pg.must(t, dup, previous)
	seed(dup, acc(q(30), "ACTIVE"), sub(q(20), q(30), false), sub(q(21), q(30), true))
	ledgers(dup)
	const perAccount = `SELECT count(*), count(DISTINCT account_id), (SELECT count(*) FROM fleet_core.account) FROM fleet_core.subscription;`
	if pg.must(t, dup, perAccount) != "2|1|1" || pg.must(t, dup, counts) != wantCounts || pg.must(t, dup, present) != "0" {
		t.Fatal("predecessor did not accept complete duplicate data")
	}
	dupBefore := pg.must(t, dup, state)
	dupHistory := pg.must(t, dup, history)
	for range 2 {
		pg.wantError(t, dup, script, "multiple subscriptions for one account")
		if pg.must(t, dup, present) != "0" || pg.must(t, dup, state) != dupBefore || pg.must(t, dup, history) != dupHistory {
			t.Fatal("refused 0005 changed history, data or constraints")
		}
		if pg.must(t, dup, perAccount) != "2|1|1" || pg.must(t, dup, counts) != wantCounts {
			t.Fatal("refused 0005 changed duplicate data or spending")
		}
	}
	if got := pg.must(t, dup, "SELECT count(*) FILTER (WHERE version = 5), count(*) FROM fleet_core.schema_migrations;"); got != "0|10" {
		t.Fatal("refused 0005 was recorded")
	}
	pg.must(t, dup, previous)
	if pg.must(t, dup, history) != dupHistory {
		t.Fatal("old bootstrap changed refused database history")
	}
}
