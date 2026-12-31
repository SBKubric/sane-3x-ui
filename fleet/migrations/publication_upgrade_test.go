package migrations

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// indexRowSizeWant is a reject sentinel meaning "any PostgreSQL index size diagnostic".
const indexRowSizeWant = "\x00index-row-size"

// indexRowSizeError matches the two PostgreSQL index size ERROR forms (which one
// appears depends on the server version and the index code path).
var indexRowSizeError = regexp.MustCompile(`(?:^|\s)ERROR:\s+index row (?:requires \d+ bytes, maximum size is \d+|size \d+ exceeds btree version 4 maximum \d+)\b`)

func isIndexRowSizeError(line string) bool { return indexRowSizeError.MatchString(line) }

func TestIndexRowSizeDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		want bool
	}{
		{"requires form", "psql:<stdin>:1: ERROR:  index row requires 22720 bytes, maximum size is 8191", true},
		{"requires form other numbers", "ERROR:  index row requires 9000 bytes, maximum size is 8160", true},
		{"btree form", "psql:<stdin>:1: ERROR:  index row size 3416 exceeds btree version 4 maximum 2704 for index \"x\"", true},
		{"btree form other numbers", "ERROR:  index row size 9999 exceeds btree version 4 maximum 2704", true},
		{"duplicate key", "psql:<stdin>:1: ERROR:  duplicate key value violates unique constraint \"x\"", false},
		{"null value", "ERROR:  null value in column \"revision\" violates not-null constraint", false},
		{"value too long", "ERROR:  value too long for type character varying(10)", false},
		{"unrelated row size", "ERROR:  row is too big: size 9000, maximum size 8160", false},
		{"not an ERROR", "WARNING:  index row requires 22720 bytes, maximum size is 8191", false},
		{"no prefix", "index row requires 22720 bytes, maximum size is 8191", false},
		{"missing number", "ERROR:  index row requires bytes, maximum size is 8191", false},
		{"missing maximum", "ERROR:  index row requires 22720 bytes", false},
		{"non-numeric size", "ERROR:  index row size big exceeds btree version 4 maximum 2704", false},
		{"other btree version", "ERROR:  index row size 3416 exceeds btree version 3 maximum 2704", false},
		{"no error line", "no PostgreSQL ERROR line", false},
	} {
		if got := isIndexRowSizeError(tc.line); got != tc.want {
			t.Errorf("%s: isIndexRowSizeError = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// checkPublicationUpgrade applies the E08 publication index on top of a populated
// E07 database. All identifiers and values are synthetic; failures report only a
// label and PostgreSQL's ERROR line, never the statement text.
func checkPublicationUpgrade(t *testing.T, pg postgresTest, plan []Migration, script string) {
	t.Helper()
	if len(plan) != 8 || plan[6].Version != 203 || plan[7].Version != 300 {
		t.Fatal("expected the seven-version E07 prefix followed by registered E08 version 300")
	}
	db := pg.createDB(t, "fleet_upgrade_publication")
	previous := fixtureScript(t, plan[:7]...)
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
	const schemas = `SELECT coalesce(string_agg(nspname, ',' ORDER BY nspname), '') FROM pg_namespace WHERE nspname LIKE 'fleet%';`
	const absent = `SELECT to_regnamespace('fleet_feed') IS NULL;`
	const table = `fleet_feed.published_projection`
	const snapshot = `SELECT count(*) || '|' || coalesce(md5(string_agg(t::text, ';' ORDER BY t::text)), '') FROM ` + table + ` AS t;`

	if pg.must(t, db, seed) != "ok" {
		t.Fatal("E07 seed failed")
	}
	receipt := pg.must(t, db, claim)
	if !strings.HasPrefix(receipt, "ok|") || pg.must(t, db, report) != "ok|1" {
		t.Fatal("E07 writers failed before the E08 upgrade")
	}
	checkE07 := func() {
		t.Helper()
		if pg.must(t, db, balance) != "100|10|30|0|10|f|1|1" {
			t.Fatal("E07 balance changed")
		}
		if pg.must(t, db, claim) != receipt || pg.must(t, db, report) != "ok|1" {
			t.Fatal("E07 replay changed its receipt")
		}
		if pg.must(t, db, balance) != "100|10|30|0|10|f|1|1" {
			t.Fatal("E07 replay changed the balance")
		}
	}
	checkE07()
	before := pg.must(t, db, history)
	schemasBefore := pg.must(t, db, schemas)

	// Failure after the DDL must roll back both the schema and the ledger row.
	broken := append([]Migration(nil), plan...)
	broken[7].SQL += "\nSELECT 1 / 0;"
	pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
	if pg.must(t, db, history) != before || pg.must(t, db, absent) != "t" || pg.must(t, db, schemas) != schemasBefore {
		t.Fatal("failed E08 migration left schema or ledger changes")
	}
	checkE07()

	pg.must(t, db, script)
	after := pg.must(t, db, history)
	added, ok := strings.CutPrefix(after, before+"\n")
	if !ok || strings.Contains(added, "\n") || !strings.HasPrefix(added, fmt.Sprintf("300|%x|", sha256.Sum256([]byte(plan[7].SQL)))) {
		t.Fatal("expected exactly one new 300 history row and unchanged prior rows")
	}
	schemasAfter := pg.must(t, db, schemas)
	if !strings.Contains(","+schemasAfter+",", ",fleet_feed,") || strings.Count(schemasAfter, ",") != strings.Count(schemasBefore, ",")+1 {
		t.Fatal("upgrade must add fleet_feed and no other fleet schema")
	}
	if got := pg.must(t, db, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'fleet_feed' AND c.relkind IN ('r','p','v','m','f','S');`); got != "1" {
		t.Fatalf("fleet_feed must hold exactly one relation, got %s", got)
	}
	checkE07()

	// Exact column set, NOT NULL, types, C collation and primary key order.
	cols := pg.must(t, db, `SELECT string_agg(a.attname || ':' || format_type(a.atttypid, NULL) || ':' || a.attnotnull
|| ':' || coalesce(co.collname, '-'), ',' ORDER BY a.attnum)
FROM pg_attribute a LEFT JOIN pg_collation co ON co.oid = a.attcollation AND a.attcollation <> 0
WHERE a.attrelid = '`+table+`'::regclass AND a.attnum > 0 AND NOT a.attisdropped;`)
	const wantCols = "account_id:uuid:true:-,subscription_id:uuid:true:-,bearer_revision:text:true:C,representation:text:true:C,revision:text:true:C,object_id:text:true:C,protected_ref:uuid:true:-"
	if cols != wantCols {
		t.Fatalf("unexpected columns: %s", cols)
	}
	if got := pg.must(t, db, `SELECT string_agg(a.attname, ',' ORDER BY k.ord) FROM pg_index i
CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
WHERE i.indrelid = '`+table+`'::regclass AND i.indisprimary;`); got != "account_id,subscription_id,bearer_revision,representation,revision" {
		t.Fatalf("unexpected primary key: %s", got)
	}

	// Synthetic row builder; every field is a SQL expression so NULL and bad values can be tried.
	type row struct{ acct, sub, bearer, rep, rev, obj, ref string }
	q := func(s string) string { return "'" + s + "'" }
	uu := func(n int) string { return fmt.Sprintf("e8000000-0000-4000-8000-%012d", n) }
	ins := func(r row) string {
		return "INSERT INTO " + table + " (account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref) VALUES (" +
			strings.Join([]string{r.acct, r.sub, r.bearer, r.rep, r.rev, r.obj, r.ref}, ", ") + ");"
	}
	// fresh returns a valid row sharing no scope, object or reference with any other fresh row.
	fresh := func(n int) row {
		return row{q(uu(1)), q(uu(100000 + n)), q("0"), q("app/json"), q("1"), q(fmt.Sprintf("fresh-%d", n)), q(uu(200000 + n))}
	}
	errLine := func(err error) string {
		for _, l := range strings.Split(err.Error(), "\n") {
			if strings.Contains(l, "ERROR:") {
				return l
			}
		}
		return "no PostgreSQL ERROR line"
	}
	reject := func(label, sql, want string) {
		t.Helper()
		_, err := pg.query(db, sql)
		if err == nil {
			t.Fatalf("%s: unexpectedly accepted", label)
		}
		line := errLine(err)
		switch {
		case !strings.Contains(err.Error(), "ERROR:"):
			t.Fatalf("%s: not a PostgreSQL error", label)
		case want == "" && strings.Contains(line, "duplicate key"):
			t.Fatalf("%s: rejected only as a duplicate: %s", label, line)
		case want == indexRowSizeWant:
			if !isIndexRowSizeError(line) {
				t.Fatalf("%s: wrong rejection: %s", label, line)
			}
		case want != "" && !strings.Contains(line, want):
			t.Fatalf("%s: wrong rejection: %s", label, line)
		}
	}

	// Populated data: 11 rows across scopes, representations and revisions.
	A, B, S1, S2 := uu(1), uu(2), uu(11), uu(12)
	const huge128 = "340282366920938463463374607431768211456"
	const over64 = "18446744073709551616"
	type fixture struct{ acct, sub, bearer, rep, rev, obj string }
	fixtures := []fixture{
		{A, S1, "0", "app/json", "1", "obj-1"},
		// Case-sensitive representation with the same revision, then high and zero revisions.
		{A, S1, "0", "app/Json", "1", "Obj-1"},
		{A, S1, "0", "app/json", over64, "obj-2"},
		{A, S1, "0", "app/json", "9007199254740993", "obj-3"},
		{A, S1, "0", "app/json", "9007199254740992", "obj-4"},
		{A, S1, "0", "app/json", "0", "obj-5"},
		// Same revision under another bearer revision, subscription and account.
		{A, S1, "1", "app/json", "1", "obj-6"},
		{A, S2, "0", "app/json", "1", "obj-7"},
		{B, S1, "0", "app/json", "1", "obj-8"},
		// Beyond uint64 in revision and in bearer_revision.
		{A, S1, "0", "app/json", huge128, "obj-9"},
		{A, S1, "18446744073709551617", "app/json", "1", "obj-10"},
	}
	var seedRows strings.Builder
	for i, f := range fixtures {
		seedRows.WriteString(ins(row{q(f.acct), q(f.sub), q(f.bearer), q(f.rep), q(f.rev), q(f.obj), q(uu(300 + i))}))
	}
	pg.must(t, db, seedRows.String())
	lookup := func(a, s, b, rep, rev string) string {
		return pg.must(t, db, fmt.Sprintf(`SELECT object_id || '|' || protected_ref FROM %s
WHERE account_id = '%s' AND subscription_id = '%s' AND bearer_revision = '%s' AND representation = '%s' AND revision = '%s';`, table, a, s, b, rep, rev))
	}
	for i, f := range fixtures {
		if got := lookup(f.acct, f.sub, f.bearer, f.rep, f.rev); got != f.obj+"|"+uu(300+i) {
			t.Fatalf("exact lookup %d returned %q", i, got)
		}
	}
	// Near misses return nothing: the row is data, not authority.
	for _, m := range []fixture{
		{A, S1, "0", "APP/JSON", "1", ""}, {A, S1, "0", "app/json", "9007199254740994", ""},
		{A, S1, "2", "app/json", "1", ""}, {B, S2, "0", "app/json", "1", ""},
		{uu(3), S1, "0", "app/json", "1", ""},
	} {
		if got := lookup(m.acct, m.sub, m.bearer, m.rep, m.rev); got != "" {
			t.Fatalf("near-miss lookup matched: %q", got)
		}
	}
	if pg.must(t, db, fmt.Sprintf(`SELECT count(*) FROM %s WHERE account_id = '%s' AND protected_ref = '%s';`, table, B, uu(300))) != "0" {
		t.Fatal("a reference from another account matched in this scope")
	}
	if pg.must(t, db, `SELECT string_agg(object_id, ',' ORDER BY object_id) FROM `+table+` WHERE object_id IN ('Obj-1', 'obj-1');`) != "Obj-1,obj-1" {
		t.Fatal("object ids are not ordered or compared with the C collation")
	}
	populated := pg.must(t, db, snapshot)
	if !strings.HasPrefix(populated, "11|") {
		t.Fatal("unexpected populated row count")
	}

	// Conflicts: duplicates refused, no upsert, same logical revision keeps its pointer.
	f0 := fixtures[0]
	exact := row{q(f0.acct), q(f0.sub), q(f0.bearer), q(f0.rep), q(f0.rev), q(f0.obj), q(uu(300))}
	reject("exact retry", ins(exact), "duplicate key")
	retry := exact
	retry.obj, retry.ref = q("fresh-new"), q(uu(999001))
	reject("same revision new pointer", ins(retry), "duplicate key")
	reuseObj := fresh(1)
	reuseObj.obj = q(f0.obj)
	reject("object id reuse in new scope", ins(reuseObj), "duplicate key")
	reuseRef := fresh(2)
	reuseRef.ref = q(uu(300))
	reject("protected ref reuse in new scope", ins(reuseRef), "duplicate key")
	if pg.must(t, db, snapshot) != populated {
		t.Fatal("conflicting inserts changed data")
	}

	// Malformed values: every case uses fresh scope, object and reference.
	n := 10
	with := func(mut func(*row)) string { n++; r := fresh(n); mut(&r); return ins(r) }
	badUUIDs := []string{
		"00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff",
		"e8000000-0000-0000-8000-000000000001", "e8000000-0000-9000-8000-000000000001", "e8000000-0000-f000-8000-000000000001",
		"e8000000-0000-4000-0000-000000000001", "e8000000-0000-4000-7000-000000000001",
		"e8000000-0000-4000-c000-000000000001", "e8000000-0000-4000-f000-000000000001", "not-a-uuid", "",
	}
	for _, bad := range badUUIDs {
		reject("account uuid", with(func(r *row) { r.acct = q(bad) }), "")
		reject("subscription uuid", with(func(r *row) { r.sub = q(bad) }), "")
		reject("protected ref uuid", with(func(r *row) { r.ref = q(bad) }), "")
	}
	for _, good := range []string{"e8000000-0000-1000-8000-0000000000a1", "e8000000-0000-8000-b000-0000000000a2", "e8000000-0000-4000-9000-0000000000a3", "E8000000-0000-4000-A000-0000000000A4"} {
		pg.must(t, db, with(func(r *row) { r.acct = q(good) }))
	}
	if pg.must(t, db, `SELECT count(*) FROM `+table+` WHERE account_id::text = 'e8000000-0000-4000-a000-0000000000a4';`) != "1" {
		t.Fatal("uppercase UUID input was not normalized")
	}
	badDecimals := []string{"", "00", "01", "-1", "+1", "1.0", "1e3", " 1", "1 ", "0x1", "abc", "１", "٣", "1_0", "-0"}
	for _, bad := range badDecimals {
		reject("bearer_revision decimal", with(func(r *row) { r.bearer = q(bad) }), "")
		reject("revision decimal", with(func(r *row) { r.rev = q(bad) }), "")
	}
	for _, expr := range []string{`E'1\n'`, `E'\n1'`, `E'1\t'`, `'1' || chr(11)`, `'1' || chr(0x2028)`} {
		reject("bearer_revision control", with(func(r *row) { r.bearer = expr }), "")
		reject("revision control", with(func(r *row) { r.rev = expr }), "")
	}
	for _, blank := range []string{`''`, `' '`, `E'\t'`, `E'\n'`, `E'\r'`, `E'\f'`, `chr(11)`, `' ' || chr(9) || chr(11)`,
		// Go unicode.IsSpace set outside ASCII: PostgreSQL [[:space:]] under C collation misses these.
		`chr(133)`, `chr(160)`, `chr(5760)`, `chr(8195)`, `chr(8202)`, `chr(8232)`, `chr(8233)`, `chr(8239)`, `chr(8287)`, `chr(12288)`,
		`chr(160) || chr(160)`, `chr(8195) || chr(8195)`, `chr(12288) || chr(12288)`,
		`' ' || chr(160) || chr(9) || chr(8195) || E'\n' || chr(12288)`, `chr(12288) || chr(9) || chr(160)`} {
		reject("blank representation", with(func(r *row) { r.rep = blank }), "")
		reject("blank object id", with(func(r *row) { r.obj = blank }), "")
	}
	for i := range 7 {
		reject("null column", with(func(r *row) {
			fields := []*string{&r.acct, &r.sub, &r.bearer, &r.rep, &r.rev, &r.obj, &r.ref}
			*fields[i] = "NULL"
		}), "null value in column")
	}
	// Oversized labels must fail on the physical index limit, never truncate.
	bigDigits := `'1' || translate((SELECT string_agg(md5(i::text), '') FROM generate_series(1, 1000) AS i), 'abcdef', '012345')`
	bigText := `(SELECT string_agg(md5(i::text), '') FROM generate_series(1, 1000) AS i)`
	reject("huge revision", with(func(r *row) { r.rev = bigDigits }), indexRowSizeWant)
	reject("huge bearer_revision", with(func(r *row) { r.bearer = bigDigits }), indexRowSizeWant)
	reject("huge representation", with(func(r *row) { r.rep = bigText }), indexRowSizeWant)
	reject("huge object id", with(func(r *row) { r.obj = bigText }), indexRowSizeWant)
	if pg.must(t, db, `SELECT count(*) FROM `+table+` WHERE length(revision) > 1000 OR length(bearer_revision) > 1000 OR length(object_id) > 1000 OR length(representation) > 1000;`) != "0" {
		t.Fatal("oversized label was stored")
	}
	// Other representations and a case-differing object id are accepted and stay distinct.
	pg.must(t, db, with(func(r *row) { r.rep = q("text/plain"); r.obj = q("OBJ-1") }))
	// Nonblank labels containing Unicode whitespace are accepted and stored byte for byte.
	const uniRep = `'a' || chr(160) || 'b ' || chr(8195) || 'c'`
	const uniObj = `chr(12288) || 'x' || chr(8195)`
	pg.must(t, db, with(func(r *row) { r.rep = uniRep; r.obj = uniObj }))
	if got := pg.must(t, db, `SELECT encode(convert_to(representation, 'UTF8'), 'hex') || '|' || encode(convert_to(object_id, 'UTF8'), 'hex')
FROM `+table+` WHERE representation = `+uniRep+`;`); got != "61c2a06220e2808363|e3808078e28083" {
		t.Fatalf("unicode whitespace labels were not preserved exactly: %s", got)
	}
	if got := pg.must(t, db, `SELECT count(*) FROM `+table+`;`); got != "17" {
		t.Fatalf("expected 11 seed rows and 6 accepted controls, got %s", got)
	}
	populated = pg.must(t, db, snapshot)

	// UPDATE, DELETE and TRUNCATE are refused, even matching no row, and change nothing.
	for _, stmt := range []string{
		`UPDATE ` + table + ` SET object_id = object_id;`,
		`UPDATE ` + table + ` SET revision = '2' WHERE false;`,
		`DELETE FROM ` + table + `;`,
		`DELETE FROM ` + table + ` WHERE false;`,
		`TRUNCATE ` + table + `;`,
		`TRUNCATE ONLY ` + table + ` RESTART IDENTITY CASCADE;`,
	} {
		reject(stmt[:6], stmt, "immutable publication")
		if pg.must(t, db, snapshot) != populated {
			t.Fatalf("%s changed data", stmt[:6])
		}
	}

	// No PUBLIC access, no grants: a role with no privileges sees nothing.
	pg.must(t, db, `CREATE ROLE e08_probe_none NOLOGIN; CREATE ROLE e08_probe_rw NOLOGIN; CREATE ROLE e08_probe_ro NOLOGIN;`)
	if got := pg.must(t, db, `SELECT has_schema_privilege('e08_probe_none', 'fleet_feed', 'USAGE, CREATE'),
has_table_privilege('e08_probe_none', '`+table+`', 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER'),
has_any_column_privilege('e08_probe_none', '`+table+`', 'SELECT, INSERT, UPDATE, REFERENCES'),
(SELECT coalesce(bool_or(has_function_privilege('e08_probe_none', p.oid, 'EXECUTE')), false) FROM pg_proc p WHERE p.pronamespace = 'fleet_feed'::regnamespace);`); got != "f|f|f|f" {
		t.Fatalf("PUBLIC has access: %s", got)
	}
	if got := pg.must(t, db, `SELECT
(SELECT count(*) FROM pg_namespace n, aclexplode(n.nspacl) a WHERE n.nspname = 'fleet_feed' AND a.grantee <> n.nspowner) +
(SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a WHERE c.oid = '`+table+`'::regclass AND a.grantee <> c.relowner) +
(SELECT count(*) FROM pg_proc p, aclexplode(p.proacl) a WHERE p.pronamespace = 'fleet_feed'::regnamespace AND a.grantee <> p.proowner);`); got != "0" {
		t.Fatalf("migration granted access to non-owners: %s", got)
	}
	if pg.must(t, db, `SELECT count(*) FROM pg_proc WHERE pronamespace = 'fleet_feed'::regnamespace AND prosecdef;`) != "0" {
		t.Fatal("E08 function must not be SECURITY DEFINER")
	}
	pg.wantError(t, db, `SET ROLE e08_probe_none; SELECT count(*) FROM `+table+`;`, "permission denied")
	pg.wantError(t, db, `SET ROLE e08_probe_none; `+ins(fresh(900)), "permission denied")

	// Later service grants (done here as test setup only): ingestion INSERT+SELECT, consumer SELECT.
	pg.must(t, db, `GRANT USAGE ON SCHEMA fleet_feed TO e08_probe_rw, e08_probe_ro;
GRANT INSERT, SELECT ON `+table+` TO e08_probe_rw; GRANT SELECT ON `+table+` TO e08_probe_ro;`)
	pg.must(t, db, `SET ROLE e08_probe_rw; `+ins(fresh(901)))
	for _, stmt := range []string{`UPDATE ` + table + ` SET revision = '2';`, `DELETE FROM ` + table + `;`, `TRUNCATE ` + table + `;`} {
		pg.wantError(t, db, `SET ROLE e08_probe_rw; `+stmt, "permission denied")
	}
	pg.wantError(t, db, `SET ROLE e08_probe_ro; `+ins(fresh(902)), "permission denied")
	if pg.must(t, db, `SET ROLE e08_probe_ro; SELECT count(*) FROM `+table+`;`) != "18" {
		t.Fatal("consumer role cannot read the ingested row")
	}
	populated = pg.must(t, db, snapshot)

	// Rerun and downgrade keep data, history and E07 state untouched.
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || pg.must(t, db, snapshot) != populated {
		t.Fatal("rerun changed history or published rows")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 300")
	if pg.must(t, db, history) != after || pg.must(t, db, snapshot) != populated {
		t.Fatal("refused downgrade changed history or published rows")
	}
	checkE07()

	// A pre-existing unregistered fleet_feed schema blocks the migration and survives it.
	other := pg.createDB(t, "fleet_upgrade_publication_foreign")
	pg.must(t, other, previous)
	pg.must(t, other, `CREATE SCHEMA fleet_feed; CREATE TABLE fleet_feed.preexisting (id int);`)
	otherHistory := pg.must(t, other, history)
	pg.wantError(t, other, script, `schema "fleet_feed" already exists`)
	if pg.must(t, other, history) != otherHistory ||
		pg.must(t, other, `SELECT to_regclass('fleet_feed.preexisting') IS NOT NULL AND to_regclass('`+table+`') IS NULL;`) != "t" {
		t.Fatal("E08 migration modified an unregistered schema")
	}
}
