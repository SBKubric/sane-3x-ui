package migrations

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// checkCheckpointUpgrade applies E08 version 304 (owner_checkpoint) on top of
// the exact previous 13-migration plan with a populated publication, sealed
// row, bearer row, usage row and nonzero spent ledger. Every value is
// synthetic; failures report labels only.
func checkCheckpointUpgrade(t *testing.T, rawPG postgresTest, plan []Migration, script string) {
	t.Helper()
	pg := usageDB{rawPG}
	if len(plan) != 14 || plan[12].Version != 303 || plan[13].Version != 304 {
		t.Fatal("expected the registered plan to end with E08 versions 303 and 304")
	}
	const table = "fleet_feed.owner_checkpoint"
	db := pg.createDB(t, "fleet_upgrade_checkpoint")
	previous := fixtureScript(t, plan[:13]...)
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

	uu := func(n int) string { return fmt.Sprintf("e8000000-0000-4000-8000-%012d", n) }
	const ref = "e8000000-0000-4000-8000-000000000101"
	pg.must(t, db, fmt.Sprintf(`INSERT INTO fleet_feed.published_projection
(account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref)
VALUES ('%s', '%s', '0', 'app/json', '1', 'checkpoint-obj', '%s');
INSERT INTO fleet_feed.published_usage (protected_ref, epoch, authority_watermark, as_of_ns, valid_until_ns, up_bytes, down_bytes, observed_at_ns, reporters)
VALUES ('%s', 1, '1', 10, 20, 7, 3, 5, '[{"chain":"e8000000-0000-4000-8000-000000000a01","incarnation":"e8000000-0000-4000-8000-000000000a02","node":"e8000000-0000-4000-8000-000000000a03","assignment":"e8000000-0000-4000-8000-000000000a04","generation":1,"min_ack":1}]');
INSERT INTO fleet_feed.published_sealed (protected_ref, sealed) VALUES ('%s', convert_to(repeat('a', 29), 'UTF8'));
INSERT INTO fleet_feed.bearer_credential (digest, account_id, subscription_id, bearer_revision)
VALUES (decode(repeat('ab', 32), 'hex'), '%s', '%s', '0');`, uu(200), uu(400), ref, ref, ref, uu(200), uu(400)))

	const history = `SELECT version, encode(sha256,'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
	const absent = `SELECT to_regclass('` + table + `') IS NULL;`
	const relations = `SELECT count(*) FROM pg_class WHERE relnamespace = 'fleet_feed'::regnamespace AND relkind IN ('r','p','v','m','f','S');`
	const functions = `SELECT count(*) FROM pg_proc WHERE pronamespace = 'fleet_feed'::regnamespace;`
	hash := func(rel string) string {
		return `SELECT count(*) || '|' || coalesce(md5(string_agg(t::text, ';' ORDER BY t::text)), '') FROM ` + rel + ` AS t;`
	}
	seeded := func() string {
		t.Helper()
		return pg.must(t, db, `SELECT quota,spent,reserved,ledger.quarantined,used,byte_grant.quarantined,
    (SELECT count(*) FROM fleet_accounting.usage_event), (SELECT ack_seq FROM fleet_accounting.usage_cursor)
    FROM fleet_accounting.ledger CROSS JOIN fleet_accounting.byte_grant;`) + "#" +
			pg.must(t, db, hash("fleet_feed.published_projection")) + "#" +
			pg.must(t, db, hash("fleet_feed.published_usage")) + "#" +
			pg.must(t, db, hash("fleet_feed.published_sealed")) + "#" +
			pg.must(t, db, hash("fleet_feed.bearer_credential"))
	}
	state, before := seeded(), pg.must(t, db, history)
	if !strings.HasPrefix(state, "100|10|30|0|10|f|1|1#1|") || !strings.Contains(state, "#1|") || pg.must(t, db, absent) != "t" {
		t.Fatal("unexpected starting state")
	}
	relBefore, fnBefore := pg.must(t, db, relations), pg.must(t, db, functions)

	// Failure after the DDL rolls everything back.
	broken := append([]Migration(nil), plan...)
	broken[13].SQL += "\nSELECT 1 / 0;"
	pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
	if pg.must(t, db, history) != before || pg.must(t, db, absent) != "t" || seeded() != state ||
		pg.must(t, db, relations) != relBefore || pg.must(t, db, functions) != fnBefore {
		t.Fatal("failed 0304 left objects, ledger or data changes")
	}

	// Retry adds exactly one history row; no backfill or inference; repeat is a no-op.
	pg.must(t, db, script)
	after := pg.must(t, db, history)
	added, ok := strings.CutPrefix(after, before+"\n")
	if !ok || strings.Contains(added, "\n") || !strings.HasPrefix(added, fmt.Sprintf("304|%x|", sha256.Sum256([]byte(plan[13].SQL)))) {
		t.Fatal("expected exactly one new 304 history row and unchanged prior rows")
	}
	if seeded() != state || pg.must(t, db, `SELECT count(*) FROM `+table+`;`) != "0" {
		t.Fatal("upgrade changed data or backfilled a checkpoint")
	}
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || seeded() != state {
		t.Fatal("repeat changed history or data")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 304")
	if pg.must(t, db, history) != after || seeded() != state {
		t.Fatal("refused downgrade changed history or data")
	}
	if pg.must(t, db, relations) != fmt.Sprint(atoiOrFatal(t, relBefore)+1) || pg.must(t, db, functions) != fnBefore {
		t.Fatal("upgrade must add exactly one relation and no function to fleet_feed")
	}

	// Shape: ordered columns, five-column primary key, no foreign key, one guard trigger.
	if got := pg.must(t, db, `SELECT string_agg(a.attname::text || ':' || format_type(a.atttypid, NULL)::text || ':' || a.attnotnull::text || ':' || coalesce(c.collname::text, '-'), ',' ORDER BY a.attnum)
FROM pg_attribute a LEFT JOIN pg_collation c ON c.oid = a.attcollation AND a.attcollation <> 100 AND a.attcollation <> 0
WHERE a.attrelid = '`+table+`'::regclass AND a.attnum > 0 AND NOT a.attisdropped;`); got !=
		"account_id:uuid:true:-,subscription_id:uuid:true:-,bearer_revision:text:true:C,representation:text:true:C,sequence_no:bigint:true:-,withdrawn:boolean:true:-,evidence:bytea:false:-" {
		t.Fatalf("unexpected columns: %s", got)
	}
	if got := pg.must(t, db, `SELECT (SELECT string_agg(a.attname::text, ',' ORDER BY k.ord) FROM pg_index i
  CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
  JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
  WHERE i.indrelid = '`+table+`'::regclass AND i.indisprimary) || '|' ||
(SELECT count(*) FROM pg_constraint WHERE conrelid = '`+table+`'::regclass AND contype = 'f')::text || '|' ||
(SELECT count(*) FROM pg_constraint WHERE confrelid = '`+table+`'::regclass AND contype = 'f')::text;`); got != "account_id,subscription_id,bearer_revision,representation,sequence_no|0|0" {
		t.Fatalf("unexpected keys: %s", got)
	}
	// BEFORE(2) + DELETE(8) + UPDATE(16) + TRUNCATE(32), statement-level, enabled.
	if got := pg.must(t, db, `SELECT count(*)::text || '|' || bool_and(tgenabled = 'O')::text || '|' || bool_and(tgtype = 58)::text || '|' ||
bool_and(tgfoid = 'fleet_feed.reject_publication_mutation()'::regprocedure)::text
FROM pg_trigger WHERE tgrelid = '`+table+`'::regclass AND NOT tgisinternal;`); got != "1|true|true|true" && got != "1|t|t|t" {
		t.Fatalf("unexpected triggers: %s", got)
	}

	// Constraints, with explicit column names on every insert.
	const good = "'e8000000-0000-4000-8000-000000000a11', 'e8000000-0000-4000-8000-000000000a12'"
	ins := func(ids, rev, rep, seq, withdrawn, evidence string) string {
		return fmt.Sprintf(`INSERT INTO %s (account_id, subscription_id, bearer_revision, representation, sequence_no, withdrawn, evidence)
VALUES (%s, '%s', '%s', %s, %s, %s);`, table, ids, rev, rep, seq, withdrawn, evidence)
	}
	blob := func(n int) string { return fmt.Sprintf("convert_to(repeat('a', %d), 'UTF8')", n) }
	pg.wantError(t, db, ins(good, "0", "app/json", "1", "false", "NULL"), "violates check constraint")
	pg.wantError(t, db, ins(good, "0", "app/json", "1", "false", blob(0)), "violates check constraint")
	pg.wantError(t, db, ins(good, "0", "app/json", "1", "false", blob(4194305)), "violates check constraint")
	pg.wantError(t, db, ins(good, "0", "app/json", "1", "true", blob(1)), "violates check constraint")
	pg.wantError(t, db, ins(good, "0", "app/json", "1", "true", blob(0)), "violates check constraint")
	for _, seq := range []string{"0", "-1"} {
		pg.wantError(t, db, ins(good, "0", "app/json", seq, "false", blob(1)), "violates check constraint")
	}
	for _, rev := range []string{"", "01", "-1", "a", "1 "} {
		pg.wantError(t, db, ins(good, rev, "app/json", "1", "false", blob(1)), "violates check constraint")
	}
	for _, rep := range []string{"", " ", "\t\n", "\u3000"} {
		pg.wantError(t, db, ins(good, "0", rep, "1", "false", blob(1)), "violates check constraint")
	}
	for _, ids := range []string{
		"'e8000000-0000-0000-8000-000000000a11', 'e8000000-0000-4000-8000-000000000a12'", // bad version
		"'e8000000-0000-4000-c000-000000000a11', 'e8000000-0000-4000-8000-000000000a12'", // bad variant
		"'e8000000-0000-4000-8000-000000000a11', 'e8000000-0000-9000-8000-000000000a12'", // bad version
		"'e8000000-0000-4000-8000-000000000a11', 'e8000000-0000-4000-8000-000000000a11'", // not distinct
	} {
		pg.wantError(t, db, ins(ids, "0", "app/json", "1", "false", blob(1)), "violates check constraint")
	}
	pg.wantError(t, db, ins("NULL, 'e8000000-0000-4000-8000-000000000a12'", "0", "app/json", "1", "false", blob(1)), "not-null constraint")
	pg.wantError(t, db, ins(good, "0", "app/json", "NULL", "false", blob(1)), "not-null constraint")
	pg.wantError(t, db, ins(good, "0", "app/json", "1", "NULL", blob(1)), "not-null constraint")
	if pg.must(t, db, `SELECT count(*) FROM `+table+`;`) != "0" {
		t.Fatal("refused rows left data")
	}

	// Boundary and append-only history: no finality enforced in the table itself.
	pg.must(t, db, ins(good, "0", "app/json", "1", "false", blob(1)))
	pg.must(t, db, ins(good, "0", "app/json", "2", "true", "NULL"))
	pg.must(t, db, ins(good, "0", "app/json", "3", "false", blob(4194304)))
	pg.must(t, db, ins(good, "0", "app/json", "9223372036854775807", "false", blob(1)))
	pg.must(t, db, ins(good, "0", "text/plain", "1", "false", blob(1))) // other representation
	pg.must(t, db, ins(good, "10", "app/json", "1", "false", blob(1)))  // other bearer revision
	if pg.must(t, db, `SELECT octet_length(evidence) FROM `+table+` WHERE sequence_no = 3;`) != "4194304" {
		t.Fatal("stored length differs")
	}
	pg.wantError(t, db, ins(good, "0", "app/json", "2", "false", blob(1)), "duplicate key")
	pg.wantError(t, db, ins(good, "0", "app/json", "2", "true", "NULL"), "duplicate key")

	// Immutability, including TRUNCATE; data is unchanged after each refusal.
	snap := func() string {
		return pg.must(t, db, `SELECT count(*)::text || '|' || coalesce(md5(string_agg(account_id::text || subscription_id::text || bearer_revision || representation || sequence_no::text || withdrawn::text || coalesce(encode(evidence,'hex'),'-'), ';' ORDER BY bearer_revision, representation, sequence_no)), '') FROM `+table+`;`)
	}
	populated := snap()
	for label, stmt := range map[string]string{
		"update":   "UPDATE " + table + " SET withdrawn = false;",
		"noop":     "UPDATE " + table + " SET evidence = evidence;",
		"delete":   "DELETE FROM " + table + ";",
		"truncate": "TRUNCATE " + table + ";",
		"cascade":  "TRUNCATE ONLY " + table + " RESTART IDENTITY CASCADE;",
		"empty":    "DELETE FROM " + table + " WHERE false;",
	} {
		pg.wantError(t, db, stmt, "immutable publication")
		if snap() != populated {
			t.Fatalf("%s changed data", label)
		}
	}
	// The seeded publication, bearer and usage never gained checkpoints.
	if pg.must(t, db, `SELECT count(*) FROM `+table+` WHERE account_id = '`+uu(200)+`' OR subscription_id = '`+uu(400)+`';`) != "0" || seeded() != state {
		t.Fatal("prior data gained checkpoints or changed")
	}

	// No PUBLIC access and no migration grants.
	pg.must(t, db, `CREATE ROLE e08_checkpoint_none NOLOGIN;`)
	if got := pg.must(t, db, `SELECT has_table_privilege('e08_checkpoint_none', '`+table+`', 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER'),
has_any_column_privilege('e08_checkpoint_none', '`+table+`', 'SELECT, INSERT, UPDATE, REFERENCES');`); got != "f|f" {
		t.Fatalf("PUBLIC has access: %s", got)
	}
	if got := pg.must(t, db, `SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a
WHERE c.oid = '`+table+`'::regclass AND a.grantee <> c.relowner;`); got != "0" {
		t.Fatalf("migration granted access: %s", got)
	}
	// Schema USAGE alone must not open the table (isolated test database only).
	pg.must(t, db, `GRANT USAGE ON SCHEMA fleet_feed TO e08_checkpoint_none;`)
	if got := pg.must(t, db, `SELECT has_schema_privilege('e08_checkpoint_none', 'fleet_feed', 'USAGE')::text || '|' ||
has_table_privilege('e08_checkpoint_none', '`+table+`', 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')::text;`); got != "true|false" && got != "t|f" {
		t.Fatalf("unexpected role scope with schema usage: %s", got)
	}
	pg.wantError(t, db, `SET ROLE e08_checkpoint_none; SELECT count(*) FROM `+table+`;`, "permission denied")
	pg.wantError(t, db, `SET ROLE e08_checkpoint_none; `+ins(good, "0", "app/json", "50", "false", blob(1)), "permission denied")

	// Rerun keeps history and data; the previous bootstrap still refuses.
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || snap() != populated || seeded() != state {
		t.Fatal("rerun changed history or data")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 304")
	if pg.must(t, db, history) != after || snap() != populated || seeded() != state {
		t.Fatal("refused downgrade changed history or data")
	}
}

func atoiOrFatal(t *testing.T, s string) int {
	t.Helper()
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		t.Fatal("count is not an integer")
	}
	return n
}
