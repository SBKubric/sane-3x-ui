package migrations

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// Exercise the historical 0301 -> 0004 upgrade with real EDGE_MOVE and E07 state,
// then the catalog constraints on the upgraded database. plan and script are the
// full current registration; the nine-entry predecessor is derived here.
func checkCatalogUpgrade(t *testing.T, rawPG postgresTest, plan []Migration, script string) {
	t.Helper()
	pg := usageDB{rawPG}
	var versions []string
	for _, m := range plan {
		versions = append(versions, fmt.Sprint(m.Version))
	}
	if strings.Join(versions, ",") != "1,2,3,4,200,201,202,203,300,301" {
		t.Fatal("unexpected registered order")
	}
	// Fresh backing array: never alias or mutate the caller's plan.
	prior := append(append([]Migration(nil), plan[:3]...), plan[4:]...)
	if len(prior) != 9 || prior[3].Version != 200 || prior[8].Version != 301 {
		t.Fatal("bad predecessor plan")
	}
	previous := fixtureScript(t, prior...)
	db := pg.createDB(t, "fleet_upgrade_catalog")
	pg.must(t, db, previous)

	const (
		owner  = "c0000000-0000-4000-8000-000000000001"
		other  = "c0000000-0000-4000-8000-000000000002"
		scope  = "c0000000-0000-4000-8000-000000000003"
		edgeKy = "c0000000-0000-4000-8000-000000000004"
		ledger = "c0000000-0000-4000-8000-000000000005"
		zeroH  = `decode(repeat('00',32),'hex')`
		// Old columns only, hashed: the upgrade adds a column, so whole-row text would change.
		state = `SELECT 'h', version::text, encode(sha256,'hex'), xmin::text, ctid::text, applied_at::text FROM fleet_core.schema_migrations WHERE version <> 4
UNION ALL SELECT 'o', md5(concat_ws('|', id, owner_id, target_id, kind, idempotency_key, encode(request_hash,'hex'), revision, phase, status)), xmin::text, ctid::text, '', '' FROM fleet_core.operation WHERE kind IN ('EDGE_MOVE','EDGE_MOVE_ROLLBACK')
UNION ALL SELECT 'a', md5(a::text), xmin::text, ctid::text, '', '' FROM fleet_core.audit a
UNION ALL SELECT 'b', md5(b::text), xmin::text, ctid::text, '', '' FROM fleet_core.outbox b
UNION ALL SELECT 'l', md5(l::text), xmin::text, ctid::text, '', '' FROM fleet_accounting.ledger l
UNION ALL SELECT 'c', md5(conname || pg_get_constraintdef(oid)), '', '', '', '' FROM pg_constraint WHERE conrelid IN ('fleet_core.audit'::regclass, 'fleet_core.outbox'::regclass)
UNION ALL SELECT 'f', md5(pg_get_functiondef(p)), '', '', '', '' FROM unnest(ARRAY['fleet_core.start_operation(uuid,uuid,text,uuid,bytea)',
 'fleet_core.advance_operation(uuid,uuid,text,uuid,uuid,bigint,text,text,text,text)', 'fleet_core.record_operation_event(uuid,bigint,uuid,text,text)']::regprocedure[]) p
ORDER BY 1, 2, 3;`
		absent = `SELECT to_regclass('fleet_core.account') IS NULL AND to_regclass('fleet_core.subscription') IS NULL
AND NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'fleet_core.operation'::regclass AND attname = 'result_subscription_id' AND NOT attisdropped)
AND NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'fleet_core.operation'::regclass AND NOT tgisinternal);`
	)
	startOp := func(kind, key string) string {
		return fmt.Sprintf(`SELECT outcome, operation_id FROM fleet_core.start_operation('%s','%s','%s','%s',%s);`, owner, scope, kind, key, zeroH)
	}
	// Real E02 and E07 state from the predecessor's own writers.
	created, edgeID, ok := strings.Cut(pg.must(t, db, startOp("EDGE_MOVE", edgeKy)), "|")
	if !ok || created != "created" || len(edgeID) != 36 {
		t.Fatal("could not seed EDGE_MOVE")
	}
	if got := pg.must(t, db, fmt.Sprintf(`SELECT fleet_accounting.open_ledger('%s', 3, 100, 30);`, ledger)); got != "ok" {
		t.Fatal("seed ledger failed")
	}
	if got := pg.must(t, db, `SELECT (SELECT count(*) FROM fleet_core.audit), (SELECT count(*) FROM fleet_core.outbox), (SELECT spent FROM fleet_accounting.ledger);`); got != "1|1|30" {
		t.Fatal("unexpected seed counts")
	}
	// Old check: catalog kind is refused, an edge kind is accepted (both rolled back).
	oldCheck := func() {
		t.Helper()
		const cause = `new row for relation "operation" violates check constraint "operation_kind_check"`
		pg.wantError(t, db, startOp("SUBSCRIPTION_CREATE", "c0000000-0000-4000-8000-0000000000f1"), cause)
		if got := pg.must(t, db, "BEGIN;\n"+startOp("EDGE_MOVE_ROLLBACK", "c0000000-0000-4000-8000-0000000000f2")+"\nROLLBACK;"); !strings.HasPrefix(got, "created|") {
			t.Fatal("old check positive control failed")
		}
	}
	oldCheck()
	before := pg.must(t, db, state)
	if strings.Count(before, "\n") < 9 {
		t.Fatal("snapshot too small")
	}

	// Failure at the very end of 0004 leaves nothing behind.
	broken := append([]Migration(nil), plan...)
	broken[3].SQL += "\nSELECT 1 / 0;"
	pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
	if pg.must(t, db, absent) != "t" || pg.must(t, db, state) != before {
		t.Fatal("failed 0004 left objects or changed existing state")
	}
	oldCheck()

	// Retry, repeat and downgrade.
	pg.must(t, db, script)
	if pg.must(t, db, state) != before {
		t.Fatal("upgrade rewrote historical state")
	}
	if got := pg.must(t, db, `SELECT encode(sha256,'hex'), (SELECT count(*) FROM fleet_core.schema_migrations) FROM fleet_core.schema_migrations WHERE version = 4;`); got != fmt.Sprintf("%x|10", sha256.Sum256([]byte(plan[3].SQL))) {
		t.Fatal("unexpected 0004 record")
	}
	const history = `SELECT version, encode(sha256,'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
	after := pg.must(t, db, history)
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 4")
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || pg.must(t, db, state) != before {
		t.Fatal("downgrade or repeat changed migration history")
	}
	if got := pg.must(t, db, `SELECT result_subscription_id IS NULL FROM fleet_core.operation WHERE id = '`+edgeID+`';`); got != "t" {
		t.Fatal("seeded edge operation gained a result")
	}

	// Public privileges and the immutability trigger function.
	if got := pg.must(t, db, `SELECT count(*) FROM information_schema.role_table_grants WHERE grantee = 'PUBLIC' AND table_schema = 'fleet_core' AND table_name IN ('account','subscription');`); got != "0" {
		t.Fatal("PUBLIC has table privileges")
	}
	if got := pg.must(t, db, `SELECT count(*), bool_and(t.tgtype = 27), bool_and(NOT p.prosecdef), bool_and(p.proconfig = ARRAY['search_path=pg_catalog, pg_temp']),
 count(*) FILTER (WHERE EXISTS (SELECT 1 FROM aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a WHERE a.grantee = 0))
 FROM pg_trigger t JOIN pg_proc p ON p.oid = t.tgfoid WHERE t.tgrelid = 'fleet_core.operation'::regclass AND NOT t.tgisinternal;`); got != "1|t|t|t|0" {
		t.Fatal("unexpected immutability trigger shape")
	}

	// Catalog shape. Fragments are filled from a map so each case changes one field.
	const (
		opIns  = `INSERT INTO fleet_core.operation (id, owner_id, target_id, kind, idempotency_key, request_hash, revision, phase, status, result_subscription_id) VALUES ({op}, {owner}, {scope}, {kind}, {key}, ` + zeroH + `, {rev}, {phase}, {status}, {res})`
		accIns = `INSERT INTO fleet_core.account (id, owner_id, display_name, state, revision) VALUES ({acc}, {owner}, {name}, {state}, {accrev});`
		subIns = `INSERT INTO fleet_core.subscription (id, owner_id, account_id, revision, epoch, quota_bytes, expires_at_ns, enabled, revoked) VALUES ({sub}, {subowner}, {acc}, 1, {epoch}, {qty}, {exp}, true, false);`
		evIns  = `SELECT fleet_core.record_operation_event({op}, 1, {owner}, 'COMMITTED', 'SUCCEEDED');`
		pair   = opIns + ";\n" + accIns + "\n" + subIns
	)
	q := func(n int) string { return fmt.Sprintf("'c0000000-0000-4000-8000-%012d'", n) }
	fill := func(tpl string, over map[string]string) string {
		v := map[string]string{"op": q(10), "sub": q(11), "acc": q(12), "key": q(13), "owner": "'" + owner + "'", "scope": "'" + scope + "'",
			"kind": "'SUBSCRIPTION_CREATE'", "rev": "1", "phase": "'COMMITTED'", "status": "'SUCCEEDED'", "name": "'catalog'", "state": "'ACTIVE'",
			"accrev": "1", "epoch": "0", "qty": "100", "exp": "1000"}
		for k, s := range over {
			v[k] = s
		}
		if _, ok := v["subowner"]; !ok {
			v["subowner"] = v["owner"]
		}
		if _, ok := v["res"]; !ok {
			v["res"] = v["sub"]
		}
		var kv []string
		for k, s := range v {
			kv = append(kv, "{"+k+"}", s)
		}
		return strings.NewReplacer(kv...).Replace(tpl)
	}
	// Valid pairs are checked with constraints forced immediate, then rolled back.
	dry := func(body string) string { return "BEGIN;\n" + body + "\nSET CONSTRAINTS ALL IMMEDIATE;\nROLLBACK;" }
	const (
		checkSub = `new row for relation "subscription" violates check constraint`
		checkAcc = `new row for relation "account" violates check constraint`
		checkOp  = `new row for relation "operation" violates check constraint "operation_kind_check"`
		fkOp     = `insert or update on table "operation" violates foreign key constraint "operation_result_subscription_fkey"`
		uqOp     = `duplicate key value violates unique constraint "operation_result_subscription_id_key"`
	)
	for i, ok := range []map[string]string{nil, {"qty": "NULL"}, {"qty": "0"}, {"exp": "NULL"}, {"exp": "0"}, {"exp": "253402300799999999999"},
		{"kind": "'EDGE_MOVE'", "res": "NULL", "phase": "'PLAN'", "status": "'PENDING'"}, {"kind": "'EDGE_MOVE_ROLLBACK'", "res": "NULL", "rev": "5", "phase": "'RESERVED'", "status": "'RUNNING'"}} {
		if got := pg.must(t, db, dry(fill(pair, ok))); got != "" {
			t.Fatalf("positive control %d failed", i)
		}
	}
	// Owner isolation before anything is committed: the only difference between the
	// control and the failing case is the operation owner; the constraint is named.
	ownerSetup := func(opOwner string) string {
		return dry(fill(accIns+"\n"+subIns, nil) + "\n" + fill(opIns, map[string]string{"owner": opOwner}) + ";")
	}
	if pg.must(t, db, ownerSetup("'"+owner+"'")) != "" {
		t.Fatal("matching owner positive control failed")
	}
	pg.wantError(t, db, ownerSetup(q(2)), fkOp)
	for name, c := range map[string]struct {
		over map[string]string
		want string
	}{
		"fractional time":        {map[string]string{"exp": "1000.5"}, checkSub},
		"negative time":          {map[string]string{"exp": "-1"}, checkSub},
		"time beyond year 9999":  {map[string]string{"exp": "253402300800000000000"}, checkSub},
		"negative quota":         {map[string]string{"qty": "-1"}, checkSub},
		"negative epoch":         {map[string]string{"epoch": "-1"}, checkSub},
		"account equals sub":     {map[string]string{"sub": q(12)}, checkSub},
		"empty display name":     {map[string]string{"name": "''"}, checkAcc},
		"unknown state":          {map[string]string{"state": "'GONE'"}, checkAcc},
		"zero account revision":  {map[string]string{"accrev": "0"}, checkAcc},
		"wrong owner":            {map[string]string{"subowner": q(2)}, `insert or update on table "subscription" violates foreign key constraint`},
		"catalog revision 2":     {map[string]string{"rev": "2"}, checkOp},
		"catalog pending":        {map[string]string{"phase": "'PLAN'", "status": "'PENDING'"}, checkOp},
		"catalog running":        {map[string]string{"phase": "'RESERVED'", "status": "'RUNNING'"}, checkOp},
		"catalog without result": {map[string]string{"res": "NULL"}, checkOp},
		"edge with result":       {map[string]string{"kind": "'EDGE_MOVE'", "phase": "'PLAN'", "status": "'PENDING'"}, checkOp},
		"edge committed result":  {map[string]string{"kind": "'EDGE_MOVE_ROLLBACK'"}, checkOp},
		"unknown kind":           {map[string]string{"kind": "'SUBSCRIPTION_DELETE'"}, checkOp},
	} {
		if _, err := pg.query(db, dry(fill(pair, c.over))); err == nil {
			t.Errorf("%s: statement succeeded", name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: wrong cause: %s", name, usageErrorLine(err))
		}
	}
	// The result reference is deferred: an orphan only fails at COMMIT; a paired insert commits.
	pg.wantError(t, db, "BEGIN;\n"+fill(opIns, map[string]string{"res": q(99)})+";\nCOMMIT;", fkOp)
	if got := pg.must(t, db, `SELECT count(*) FROM fleet_core.operation WHERE kind = 'SUBSCRIPTION_CREATE';`); got != "0" {
		t.Fatal("orphan committed")
	}
	pg.must(t, db, "BEGIN;\n"+fill(pair+"\n"+evIns, nil)+"\nCOMMIT;")
	const catalog = `SELECT o.kind, o.revision, o.phase, o.status, encode(o.request_hash,'hex'), o.result_subscription_id = s.id, s.owner_id = o.owner_id,
 (SELECT count(*) FROM fleet_core.audit WHERE operation_id = o.id), (SELECT count(*) FROM fleet_core.outbox WHERE operation_id = o.id)
 FROM fleet_core.operation o JOIN fleet_core.subscription s ON s.id = o.result_subscription_id;`
	wantCatalog := "SUBSCRIPTION_CREATE|1|COMMITTED|SUCCEEDED|" + strings.Repeat("00", 32) + "|t|t|1|1"
	if got := pg.must(t, db, catalog); got != wantCatalog {
		t.Fatal("unexpected committed catalog pair")
	}

	// Permanent mapping and immutability. Each rejection names its exact cause.
	const immutable = "immutable subscription create operation"
	cat := fill("{op}", nil)
	edge := "'" + edgeID + "'"
	upd := `UPDATE fleet_core.operation SET request_hash = decode(repeat('11',32),'hex') WHERE id = `
	if got := pg.must(t, db, "BEGIN;\n"+upd+edge+";\nDELETE FROM fleet_core.outbox WHERE operation_id = "+edge+";\nROLLBACK;"); got != "" {
		t.Fatal("edge rows must stay mutable")
	}
	adv := func(kind, id, from, fromS, next, nextS string) string {
		return fmt.Sprintf(`SELECT outcome, revision, phase, status FROM fleet_core.advance_operation('%s','%s','%s',%s,'%s',1,'%s','%s','%s','%s');`, owner, scope, kind, id, owner, from, fromS, next, nextS)
	}
	for name, c := range map[string]struct{ sql, want string }{
		"update hash":           {upd + cat + ";", immutable},
		"delete":                {`DELETE FROM fleet_core.operation WHERE id = ` + cat + ";", immutable},
		"edge becomes catalog":  {`UPDATE fleet_core.operation SET kind = 'SUBSCRIPTION_CREATE', phase = 'COMMITTED', status = 'SUCCEEDED', result_subscription_id = ` + q(11) + ` WHERE id = ` + edge + ";", immutable},
		"advance catalog":       {adv("SUBSCRIPTION_CREATE", cat, "COMMITTED", "SUCCEEDED", "RESERVED", "RUNNING"), immutable},
		"start same key":        {fmt.Sprintf(`SELECT * FROM fleet_core.start_operation('%s','%s','SUBSCRIPTION_CREATE','c0000000-0000-4000-8000-000000000013',%s);`, owner, scope, zeroH), checkOp},
		"second op same result": {fill(opIns, map[string]string{"op": q(20), "key": q(21)}) + ";", uqOp},
	} {
		if _, err := pg.query(db, "BEGIN;\n"+c.sql+"\nROLLBACK;"); err == nil {
			t.Errorf("%s: statement succeeded", name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: wrong cause: %s", name, usageErrorLine(err))
		}
	}
	// Exact replay of the committed operation is a no-op conflict.
	if got := pg.must(t, db, fill(opIns, nil)+` ON CONFLICT (owner_id, target_id, kind, idempotency_key) DO NOTHING RETURNING id;`); got != "" {
		t.Fatal("replay inserted")
	}
	if got := pg.must(t, db, catalog); got != wantCatalog {
		t.Fatal("rejections changed the catalog pair")
	}
	// The edge caller still advances its own operation.
	if got := pg.must(t, db, adv("EDGE_MOVE", edge, "PLAN", "PENDING", "RESERVED", "RUNNING")); got != "advanced|2|RESERVED|RUNNING" {
		t.Fatal("edge advance failed")
	}
}
