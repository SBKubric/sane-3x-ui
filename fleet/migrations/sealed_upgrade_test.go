package migrations

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// checkSealedUpgrade applies E08 version 303 (published_sealed) on top of the
// exact previous 12-migration plan with a populated publication, usage row and
// nonzero spent ledger. Every value is synthetic; failures report labels only.
func checkSealedUpgrade(t *testing.T, rawPG postgresTest, plan []Migration, script string) {
	t.Helper()
	pg := usageDB{rawPG}
	if len(plan) != 13 || plan[9].Version != 300 || plan[10].Version != 301 || plan[11].Version != 302 || plan[12].Version != 303 {
		t.Fatal("expected the registered plan to end with E08 versions 300 through 303")
	}
	const table = "fleet_feed.published_sealed"
	db := pg.createDB(t, "fleet_upgrade_sealed")
	previous := fixtureScript(t, plan[:12]...)
	pg.must(t, db, previous)

	pg.must(t, db, `SELECT fleet_accounting.open_ledger('e7000000-0000-4000-8000-000000000001', 8, 100, 0);`)
	if !strings.HasPrefix(pg.must(t, db, `SELECT outcome, grant_id, granted, start_ns, end_ns FROM fleet_accounting.claim_bytes(
    'e7000000-0000-4000-8000-000000000001', 'e7000000-0000-4000-8000-000000000002',
    'e7000000-0000-4000-8000-000000000003', 'e7000000-0000-4000-8000-000000000004', 1,
    'e7000000-0000-4000-8000-000000000005', 'e7000000-0000-4000-8000-000000000006',
    8, 40, 8, 100, true, -1, 1000);`), "ok|") ||
		pg.must(t, db, `SELECT * FROM fleet_accounting.apply_usage(
    'e7000000-0000-4000-8000-000000000002', 'e7000000-0000-4000-8000-000000000003',
    'e7000000-0000-4000-8000-000000000004', 1, 'e7000000-0000-4000-8000-000000000005', 1,
    (SELECT jsonb_build_array(jsonb_build_object('seq',1,'subscription_id',subscription_id,
        'local_id','YQ==','epoch',epoch,'grant_id',id,'up_bytes',7,'down_bytes',3,'observed_at_ns',1001))
     FROM fleet_accounting.byte_grant));`) != "ok|1" {
		t.Fatal("E07 seed failed")
	}

	// A publication pair (projection + usage). Each sealed row needs its own.
	ref := func(n int) string { return fmt.Sprintf("e8000000-0000-4000-8000-%012d", 100+n) }
	pair := func(n int) string {
		return fmt.Sprintf(`INSERT INTO fleet_feed.published_projection
(account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref)
VALUES ('e8000000-0000-4000-8000-%012d', 'e8000000-0000-4000-8000-%012d', '0', 'app/json', '1', 'sealed-obj-%d', '%s');
INSERT INTO fleet_feed.published_usage (protected_ref, epoch, authority_watermark, as_of_ns, valid_until_ns, up_bytes, down_bytes, observed_at_ns, reporters)
VALUES ('%s', 1, '1', 10, 20, 7, 3, 5, '[{"chain":"e8000000-0000-4000-8000-000000000a01","incarnation":"e8000000-0000-4000-8000-000000000a02","node":"e8000000-0000-4000-8000-000000000a03","assignment":"e8000000-0000-4000-8000-000000000a04","generation":1,"min_ack":1}]');`,
			200+n, 400+n, n, ref(n), ref(n))
	}
	pg.must(t, db, pair(0)) // legacy pair: must never gain a sealed row.

	const history = `SELECT version, encode(sha256,'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
	const absent = `SELECT to_regclass('` + table + `') IS NULL;`
	const relations = `SELECT count(*) FROM pg_class WHERE relnamespace = 'fleet_feed'::regnamespace AND relkind IN ('r','p','v','m','f','S');`
	const functions = `SELECT count(*) FROM pg_proc WHERE pronamespace = 'fleet_feed'::regnamespace;`
	seeded := func() string {
		t.Helper()
		return pg.must(t, db, `SELECT quota,spent,reserved,ledger.quarantined,used,byte_grant.quarantined,
    (SELECT count(*) FROM fleet_accounting.usage_event), (SELECT ack_seq FROM fleet_accounting.usage_cursor)
    FROM fleet_accounting.ledger CROSS JOIN fleet_accounting.byte_grant;`) + "#" +
			pg.must(t, db, `SELECT count(*) || '|' || coalesce(md5(string_agg(t::text, ';' ORDER BY t::text)), '') FROM fleet_feed.published_projection AS t;`) + "#" +
			pg.must(t, db, `SELECT count(*) || '|' || coalesce(md5(string_agg(t::text, ';' ORDER BY t::text)), '') FROM fleet_feed.published_usage AS t;`)
	}
	state, before := seeded(), pg.must(t, db, history)
	if !strings.HasPrefix(state, "100|10|30|0|10|f|1|1#1|") || !strings.Contains(state, "#1|") || pg.must(t, db, absent) != "t" {
		t.Fatal("unexpected starting state")
	}
	relBefore, fnBefore := pg.must(t, db, relations), pg.must(t, db, functions)

	// Failure after the DDL rolls everything back.
	broken := append([]Migration(nil), plan...)
	broken[12].SQL += "\nSELECT 1 / 0;"
	pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
	if pg.must(t, db, history) != before || pg.must(t, db, absent) != "t" || seeded() != state ||
		pg.must(t, db, relations) != relBefore || pg.must(t, db, functions) != fnBefore {
		t.Fatal("failed 0303 left objects, ledger or data changes")
	}

	// Retry adds exactly one history row; no backfill; repeat is a no-op.
	pg.must(t, db, script)
	after := pg.must(t, db, history)
	added, ok := strings.CutPrefix(after, before+"\n")
	if !ok || strings.Contains(added, "\n") || !strings.HasPrefix(added, fmt.Sprintf("303|%x|", sha256.Sum256([]byte(plan[12].SQL)))) {
		t.Fatal("expected exactly one new 303 history row and unchanged prior rows")
	}
	if seeded() != state || pg.must(t, db, `SELECT count(*) FROM `+table+`;`) != "0" {
		t.Fatal("upgrade changed data or backfilled a sealed row")
	}
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || seeded() != state {
		t.Fatal("repeat changed history or data")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 303")
	if pg.must(t, db, history) != after || seeded() != state {
		t.Fatal("refused downgrade changed history or data")
	}
	gotRelations, err := strconv.Atoi(pg.must(t, db, relations))
	if err != nil {
		t.Fatal("relation count after upgrade is not an integer")
	}
	wantRelations, err := strconv.Atoi(relBefore)
	if err != nil {
		t.Fatal("relation count before upgrade is not an integer")
	}
	if gotRelations != wantRelations+1 {
		t.Fatal("upgrade must add exactly one relation to fleet_feed")
	}

	// Shape: columns, primary key, foreign key, length check, trigger.
	if got := pg.must(t, db, `SELECT string_agg(a.attname::text || ':' || format_type(a.atttypid, NULL)::text || ':' || a.attnotnull::text, ',' ORDER BY a.attname)
FROM pg_attribute a WHERE a.attrelid = '`+table+`'::regclass AND a.attnum > 0 AND NOT a.attisdropped;`); got != "protected_ref:uuid:true,sealed:bytea:true" {
		t.Fatalf("unexpected columns: %s", got)
	}
	if got := pg.must(t, db, `SELECT (SELECT count(*) FROM pg_constraint WHERE conrelid = '`+table+`'::regclass AND contype = 'p')::text || '|' ||
(SELECT count(*) FROM pg_constraint WHERE conrelid = '`+table+`'::regclass AND contype = 'f'
   AND confrelid = 'fleet_feed.published_usage'::regclass)::text || '|' ||
(SELECT count(*) FROM pg_constraint WHERE conrelid = '`+table+`'::regclass AND contype = 'f')::text || '|' ||
(SELECT count(*) FROM pg_constraint WHERE conrelid = '`+table+`'::regclass AND contype = 'c')::text;`); got != "1|1|1|1" {
		t.Fatalf("unexpected constraints: %s", got)
	}
	if got := pg.must(t, db, `SELECT count(*)::text || '|' || bool_and(tgenabled = 'O')::text || '|' || bool_and(tgtype & 1 = 1)::text
FROM pg_trigger WHERE tgrelid = '`+table+`'::regclass AND NOT tgisinternal;`); got == "" || !strings.HasSuffix(got, "|true|false") || strings.HasPrefix(got, "0|") {
		t.Fatalf("unexpected triggers: %s", got)
	}

	// Length bounds: >28 and <=4194332 octets, NOT NULL, FK to usage.
	ins := func(n int, expr string) string {
		return fmt.Sprintf("INSERT INTO %s (protected_ref, sealed) VALUES ('%s', %s);", table, ref(n), expr)
	}
	blob := func(n int) string { return fmt.Sprintf("convert_to(repeat('a', %d), 'UTF8')", n) }
	n := 0
	for _, l := range []int{0, 1, 28, 4194333, 4194400} {
		n++
		pg.must(t, db, pair(n))
		pg.wantError(t, db, ins(n, blob(l)), "violates check constraint")
	}
	n++
	pg.must(t, db, pair(n))
	pg.wantError(t, db, ins(n, "NULL"), "not-null constraint")
	pg.wantError(t, db, fmt.Sprintf("INSERT INTO %s (protected_ref, sealed) VALUES (NULL, %s);", table, blob(29)), "not-null constraint")
	// Projection-only reference (no usage row) and unknown reference are refused.
	pg.must(t, db, fmt.Sprintf(`INSERT INTO fleet_feed.published_projection
(account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref)
VALUES ('e8000000-0000-4000-8000-000000000998', 'e8000000-0000-4000-8000-000000000999', '0', 'app/json', '1', 'sealed-orphan', '%s');`, ref(90)))
	if pg.must(t, db, `SELECT (SELECT count(*) FROM fleet_feed.published_projection WHERE protected_ref = '`+ref(90)+`')::text || '|' ||
(SELECT count(*) FROM fleet_feed.published_usage WHERE protected_ref = '`+ref(90)+`')::text;`) != "1|0" {
		t.Fatal("orphan setup must have a projection and no usage row")
	}
	pg.wantError(t, db, ins(90, blob(29)), "violates foreign key constraint")
	pg.wantError(t, db, ins(91, blob(29)), "violates foreign key constraint")
	if pg.must(t, db, `SELECT count(*) FROM `+table+`;`) != "0" {
		t.Fatal("refused rows left data")
	}
	for _, l := range []int{29, 4194332} {
		n++
		pg.must(t, db, pair(n))
		pg.must(t, db, ins(n, blob(l)))
		if pg.must(t, db, `SELECT octet_length(sealed) FROM `+table+` WHERE protected_ref = '`+ref(n)+`';`) != fmt.Sprint(l) {
			t.Fatal("stored length differs")
		}
	}
	pg.wantError(t, db, ins(n, blob(29)), "duplicate key")

	// Immutability, including TRUNCATE; data is unchanged after each refusal.
	snap := func() string {
		return pg.must(t, db, `SELECT count(*)::text || '|' || coalesce(md5(string_agg(protected_ref::text || encode(sealed,'hex'), ';' ORDER BY protected_ref)), '') FROM `+table+`;`)
	}
	populated := snap()
	for label, stmt := range map[string]string{
		"update":   "UPDATE " + table + " SET sealed = " + blob(40) + ";",
		"noop":     "UPDATE " + table + " SET sealed = sealed;",
		"delete":   "DELETE FROM " + table + ";",
		"truncate": "TRUNCATE " + table + ";",
		"cascade":  "TRUNCATE ONLY " + table + " RESTART IDENTITY CASCADE;",
	} {
		pg.wantError(t, db, stmt, "immutable publication")
		if snap() != populated {
			t.Fatalf("%s changed data", label)
		}
	}
	// A zero-row statement still fires the statement-level guard.
	pg.wantError(t, db, "DELETE FROM "+table+" WHERE false;", "immutable publication")
	// The legacy pair stays without sealed data (no retrofit by migration).
	if pg.must(t, db, `SELECT count(*) FROM `+table+` WHERE protected_ref = '`+ref(0)+`';`) != "0" {
		t.Fatal("legacy pair gained a sealed row")
	}

	// No PUBLIC access and no migration grants.
	pg.must(t, db, `CREATE ROLE e08_sealed_none NOLOGIN;`)
	if got := pg.must(t, db, `SELECT has_table_privilege('e08_sealed_none', '`+table+`', 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER'),
has_any_column_privilege('e08_sealed_none', '`+table+`', 'SELECT, INSERT, UPDATE, REFERENCES');`); got != "f|f" {
		t.Fatalf("PUBLIC has access: %s", got)
	}
	if got := pg.must(t, db, `SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a
WHERE c.oid = '`+table+`'::regclass AND a.grantee <> c.relowner;`); got != "0" {
		t.Fatalf("migration granted access: %s", got)
	}
	// Schema USAGE alone must not open the table (isolated test database only).
	pg.must(t, db, `GRANT USAGE ON SCHEMA fleet_feed TO e08_sealed_none;`)
	if got := pg.must(t, db, `SELECT has_schema_privilege('e08_sealed_none', 'fleet_feed', 'USAGE')::text || '|' ||
has_table_privilege('e08_sealed_none', '`+table+`', 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')::text;`); got != "true|false" && got != "t|f" {
		t.Fatalf("unexpected role scope with schema usage: %s", got)
	}
	pg.wantError(t, db, `SET ROLE e08_sealed_none; SELECT count(*) FROM `+table+`;`, "permission denied")
	pg.wantError(t, db, `SET ROLE e08_sealed_none; INSERT INTO `+table+` (protected_ref, sealed) VALUES ('`+ref(0)+`', convert_to(repeat('a', 29), 'UTF8'));`, "permission denied")

	// Rerun keeps history and data; the previous bootstrap still refuses.
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || snap() != populated {
		t.Fatal("rerun changed history or data")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 303")
	if pg.must(t, db, history) != after || snap() != populated {
		t.Fatal("refused downgrade changed history or data")
	}
}
