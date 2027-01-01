package migrations

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// usageDB wraps the shared helper so that failures report only the first
// PostgreSQL ERROR message, cut before any quoted value, and never the DETAIL,
// STATEMENT or LINE context that can echo fixture rows.
type usageDB struct{ postgresTest }

// usageFirstError returns the first ERROR line; it is used for matching only
// and must not be printed because it can quote a value.
func usageFirstError(err error) string {
	for _, l := range strings.Split(err.Error(), "\n") {
		if i := strings.Index(l, "ERROR:"); i >= 0 {
			return strings.TrimSpace(l[i:])
		}
	}
	return "no PostgreSQL ERROR line"
}

// usageErrorLine is the printable form: cut before any quoted value.
func usageErrorLine(err error) string {
	l := usageFirstError(err)
	if j := strings.IndexAny(l, `"(`); j >= 0 {
		l = strings.TrimSpace(l[:j])
	}
	return l
}

func (pg usageDB) must(t *testing.T, db, sql string) string {
	t.Helper()
	out, err := pg.query(db, sql)
	if err != nil {
		t.Fatalf("unexpected SQL failure: %s", usageErrorLine(err))
	}
	return out
}

func (pg usageDB) wantError(t *testing.T, db, sql, want string) {
	t.Helper()
	if _, err := pg.query(db, sql); err == nil || !strings.Contains(err.Error(), want) {
		if err == nil {
			t.Fatalf("expected SQL error containing %q; statement succeeded", want)
		}
		t.Fatalf("expected SQL error containing %q; got %s", want, usageErrorLine(err))
	}
}

// checkUsageUpgrade applies E08 version 301 on top of the exact previous plan
// (through 300) with a seeded projection. All values are synthetic; failures
// report only a label and PostgreSQL's ERROR message, never row data.
func checkUsageUpgrade(t *testing.T, rawPG postgresTest, plan []Migration, script string) {
	t.Helper()
	pg := usageDB{rawPG}
	if len(plan) != 9 || plan[7].Version != 300 || plan[8].Version != 301 {
		t.Fatal("expected the registered plan to end with E08 versions 300 and 301")
	}
	const table = "fleet_feed.published_usage"
	const validator = "fleet_feed.valid_usage_reporters(jsonb)"
	const maxNS = "253402300799999999999"
	const overNS = "253402300800000000000"
	const maxInt = "9223372036854775807"
	db := pg.createDB(t, "fleet_upgrade_usage_anchor")
	previous := fixtureScript(t, plan[:8]...)
	pg.must(t, db, previous)
	uu := func(p, n int) string { return fmt.Sprintf("e9%06d-0000-4000-8000-%012d", p, n) }
	ref := func(n int) string { return uu(3, n) }
	q := func(s string) string { return "'" + s + "'" }

	// Projection rows for refs 1..12; ref 99 stays unknown.
	pg.must(t, db, `INSERT INTO fleet_feed.published_projection
SELECT 'e9000001-0000-4000-8000-000000000001', ('e9000002-0000-4000-8000-' || lpad(i::text, 12, '0'))::uuid,
    '0', 'app/json', '1', 'usage-obj-' || i, ('e9000003-0000-4000-8000-' || lpad(i::text, 12, '0'))::uuid
FROM generate_series(1, 12) AS i;`)
	const history = `SELECT version, encode(sha256,'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
	const projection = `SELECT count(*)::text || '|' || md5(string_agg(t::text, ';' ORDER BY t::text)) FROM fleet_feed.published_projection AS t;`
	const snapshot = `SELECT count(*)::text || '|' || coalesce(md5(string_agg(t::text, ';' ORDER BY t::text)), '') FROM ` + table + ` AS t;`
	const absent = `SELECT to_regclass('` + table + `') IS NULL AND to_regprocedure('` + validator + `') IS NULL;`
	before, projBefore := pg.must(t, db, history), pg.must(t, db, projection)
	if !strings.HasPrefix(projBefore, "12|") || pg.must(t, db, absent) != "t" {
		t.Fatal("unexpected starting state")
	}

	// A failure after the DDL rolls back objects and ledger row.
	broken := append([]Migration(nil), plan...)
	broken[8].SQL += "\nSELECT 1 / 0;"
	pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
	if pg.must(t, db, history) != before || pg.must(t, db, absent) != "t" {
		t.Fatal("failed 0301 left objects or ledger changes")
	}

	pg.must(t, db, script)
	after := pg.must(t, db, history)
	added, ok := strings.CutPrefix(after, before+"\n")
	if !ok || strings.Contains(added, "\n") || !strings.HasPrefix(added, fmt.Sprintf("301|%x|", sha256.Sum256([]byte(plan[8].SQL)))) {
		t.Fatal("expected exactly one new 301 history row and unchanged prior rows")
	}
	if pg.must(t, db, snapshot) != "0|" || pg.must(t, db, projection) != projBefore {
		t.Fatal("upgrade backfilled usage or changed the projection")
	}
	if got := pg.must(t, db, `SELECT count(*) FROM pg_class c WHERE c.relnamespace = 'fleet_feed'::regnamespace AND c.relkind IN ('r','p','v','m','f','S');`); got != "2" {
		t.Fatalf("fleet_feed must hold exactly two relations, got %s", got)
	}
	if got := pg.must(t, db, `SELECT count(*) FROM pg_proc WHERE pronamespace = 'fleet_feed'::regnamespace;`); got != "2" {
		t.Fatalf("fleet_feed must hold exactly two functions, got %s", got)
	}

	// Exact shape: columns (order independent), keys, trigger and validator properties.
	const wantCols = "as_of_ns:numeric:true:-,authority_watermark:text:true:C,down_bytes:bigint:true:-,epoch:bigint:true:-,expires_at_ns:numeric:false:-,observed_at_ns:bigint:true:-,pending_duration_ms:text:false:C,protected_ref:uuid:true:-,quota_bytes:text:false:C,reporters:jsonb:true:-,up_bytes:bigint:true:-,valid_until_ns:numeric:true:-"
	if got := pg.must(t, db, `SELECT string_agg(a.attname::text || ':' || format_type(a.atttypid, a.atttypmod)::text || ':' || a.attnotnull::text
|| ':' || coalesce(co.collname::text, '-'), ',' ORDER BY a.attname)
FROM pg_attribute a LEFT JOIN pg_collation co ON co.oid = a.attcollation AND a.attcollation <> 0
WHERE a.attrelid = '`+table+`'::regclass AND a.attnum > 0 AND NOT a.attisdropped;`); got != wantCols {
		t.Fatalf("unexpected columns: %s", got)
	}
	if got := pg.must(t, db, `SELECT (SELECT string_agg(a.attname::text, ',') FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
    WHERE i.indrelid = '`+table+`'::regclass AND i.indisprimary) || '|' ||
    (SELECT count(*)::text || ':' || min(confrelid::regclass::text) || ':' || min(confdeltype::text) || ':' || min(confupdtype::text) FROM pg_constraint
    WHERE conrelid = '`+table+`'::regclass AND contype = 'f');`); got != "protected_ref|1:fleet_feed.published_projection:a:a" {
		t.Fatalf("unexpected keys: %s", got)
	}
	// PostgreSQL 17 prints events canonically as DELETE OR UPDATE OR TRUNCATE.
	if got := pg.must(t, db, `SELECT count(*)::text || '|' || coalesce(string_agg(tgenabled::text, ','), '') || '|' || coalesce(string_agg(pg_get_triggerdef(oid)::text, ''), '')
FROM pg_trigger WHERE tgrelid = '`+table+`'::regclass AND NOT tgisinternal;`); !strings.HasPrefix(got, "1|O|CREATE TRIGGER ") ||
		!strings.HasSuffix(got, " BEFORE DELETE OR UPDATE OR TRUNCATE ON "+table+" FOR EACH STATEMENT EXECUTE FUNCTION fleet_feed.reject_publication_mutation()") {
		t.Fatal("unexpected trigger count, enabled state or definition")
	}
	if got := pg.must(t, db, `SELECT provolatile::text || '|' || proisstrict::text || '|' || prosecdef::text || '|' || prorettype::regtype::text || '|' || coalesce(proconfig::text, '')
FROM pg_proc WHERE oid = '`+validator+`'::regprocedure;`); got != `i|true|false|boolean|{"search_path=pg_catalog, pg_temp"}` {
		t.Fatalf("unexpected validator properties: %s", got)
	}

	// Reject helper: a rejection must be a constraint or range error, never a key error.
	reject := func(label, sql, want string) {
		t.Helper()
		_, err := pg.query(db, sql)
		if err == nil {
			t.Fatalf("%s: unexpectedly accepted", label)
		}
		full := usageFirstError(err)
		line := usageErrorLine(err)
		good := false
		if want != "" {
			good = strings.Contains(full, want)
		} else {
			for _, w := range []string{"violates check constraint", "violates not-null constraint", "out of range"} {
				good = good || strings.Contains(full, w)
			}
		}
		if !good {
			t.Fatalf("%s: wrong rejection: %s", label, line)
		}
	}

	// Roster builders.
	jq := func(s string) string { return `"` + s + `"` }
	js := func(s string) string { return "$j$" + s + "$j$::jsonb" }
	fields := []string{"chain", "incarnation", "node", "assignment", "generation", "min_ack"}
	entry := func(n int, over map[string]string) string {
		f := map[string]string{"chain": jq(uu(4, n)), "incarnation": jq(uu(5, n)), "node": jq(uu(6, n)), "assignment": jq(uu(7, n)), "generation": "1", "min_ack": "1"}
		for k, v := range over {
			f[k] = v
		}
		var parts []string
		for _, k := range fields {
			if f[k] != "-" {
				parts = append(parts, jq(k)+":"+f[k])
			}
		}
		if x, ok := over["extra"]; ok {
			parts = append(parts, `"extra":`+x)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	arr := func(es ...string) string { return "[" + strings.Join(es, ",") + "]" }
	e1, e2 := entry(1, nil), entry(2, nil)
	mk := func(ver, variant string) string {
		return "e9400000-0000-" + ver + "000-" + variant + "000-000000000001"
	}

	type rc struct {
		json string
		want bool
	}
	var rosters []rc
	for _, s := range []string{
		arr(e1), arr(e1, e2), arr(e2, e1),
		arr(e1, entry(1, map[string]string{"incarnation": jq(uu(5, 2))})),
		arr(e1, entry(2, map[string]string{"incarnation": jq(uu(5, 1))})),
		arr(e1, entry(2, map[string]string{"node": jq(uu(6, 1)), "assignment": jq(uu(7, 1))})),
		arr(entry(1, map[string]string{"generation": "0", "min_ack": maxInt}), entry(2, map[string]string{"generation": maxInt})),
		`[{"min_ack":1,"generation":0,"assignment":"` + uu(7, 1) + `","node":"` + uu(6, 1) + `","incarnation":"` + uu(5, 1) + `","chain":"` + uu(4, 1) + `"}]`,
		// Integral numbers in other spellings are exact integers once jsonb has normalized them.
		arr(entry(1, map[string]string{"generation": "1.0", "min_ack": "1e2"})),
		arr(entry(1, map[string]string{"generation": "0.0", "min_ack": "1.0"})),
		arr(entry(1, map[string]string{"generation": "9223372036854775807.0", "min_ack": "9.223372036854775807e18"})),
		arr(entry(1, map[string]string{"chain": jq(mk("1", "8"))})), arr(entry(1, map[string]string{"chain": jq(mk("8", "b"))})),
		arr(entry(1, map[string]string{"node": jq(mk("4", "9"))})), arr(entry(1, map[string]string{"assignment": jq(mk("4", "a"))})),
	} {
		rosters = append(rosters, rc{s, true})
	}
	bad := []string{
		`{}`, `"x"`, `1`, `true`, `null`, `[]`, `[null]`, `[1]`, `["x"]`, `[[]]`, `[[` + e1 + `]]`, `[{}]`, `[[],` + e1 + `]`,
		arr(e1, `{}`), arr(e1, entry(2, map[string]string{"node": "-"})),
		arr(e1, entry(2, map[string]string{"extra": "1"})), arr(entry(1, map[string]string{"extra": "null"})),
		arr(e1, entry(2, map[string]string{"generation": `"1"`})),
		// Duplicate (chain, incarnation): identical, differing elsewhere, not adjacent.
		arr(e1, e1), arr(e1, entry(1, map[string]string{"node": jq(uu(6, 9)), "assignment": jq(uu(7, 9)), "generation": "5", "min_ack": "5"})),
		arr(e1, e2, e1),
	}
	for _, f := range fields {
		bad = append(bad, arr(entry(1, map[string]string{f: "-"})))
	}
	for _, f := range fields[:4] {
		for _, v := range []string{`1`, `null`, `true`, `[]`, `{}`, jq(strings.ToUpper(uu(4, 1))), jq("not-a-uuid"), jq(""),
			jq(mk("0", "8")), jq(mk("9", "8")), jq(mk("f", "8")), jq(mk("4", "0")), jq(mk("4", "7")), jq(mk("4", "c")), jq(mk("4", "f")),
			jq("e9000000000040008000000000000001"), jq(uu(4, 1) + " "), jq("{" + uu(4, 1) + "}"), jq("urn:uuid:" + uu(4, 1)), `[` + jq(uu(4, 1)) + `]`} {
			bad = append(bad, arr(entry(1, map[string]string{f: v})))
		}
	}
	for _, f := range fields[4:] {
		for _, v := range []string{`"1"`, `true`, `null`, `1.5`, `0.5`, `-1`, `9223372036854775808`, `1e400`, `[1]`, `{}`, `"x"`,
			`1e-1`, `1.0000000000000000001`, `9223372036854775807.5`, `9223372036854775808.0`, `1e19`, `-0.5`, `-1.0`} {
			bad = append(bad, arr(entry(1, map[string]string{f: v})))
		}
	}
	// A zero minimum acknowledgement is invalid in every spelling.
	for _, v := range []string{"0", "0.0", "0e5"} {
		bad = append(bad, arr(entry(1, map[string]string{"min_ack": v})))
	}
	for _, s := range bad {
		rosters = append(rosters, rc{s, false})
	}
	var vals, want []string
	for i, r := range rosters {
		vals = append(vals, fmt.Sprintf("(%d, %s)", i, js(r.json)))
		want = append(want, fmt.Sprintf("%d:%t", i, r.want))
	}
	got := pg.must(t, db, `SELECT string_agg(n::text || ':' || fleet_feed.valid_usage_reporters(j)::text, ',' ORDER BY n) FROM (VALUES `+strings.Join(vals, ", ")+`) AS v(n, j);`)
	if gs, ws := strings.Split(got, ","), want; len(gs) != len(ws) {
		t.Fatalf("validator returned %d results for %d rosters", len(gs), len(ws))
	} else {
		for i := range ws {
			if gs[i] != ws[i] {
				t.Errorf("roster case %d: got %q, want %q", i, gs[i], ws[i])
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	if pg.must(t, db, `SELECT fleet_feed.valid_usage_reporters(NULL::jsonb) IS NULL;`) != "t" {
		t.Fatal("validator must be STRICT")
	}

	// Row builder: every value is a SQL expression; each case changes the base row only by its overrides.
	cols := []string{"protected_ref", "epoch", "authority_watermark", "quota_bytes", "pending_duration_ms", "as_of_ns", "valid_until_ns", "expires_at_ns", "up_bytes", "down_bytes", "observed_at_ns", "reporters"}
	ins := func(over map[string]string) string {
		row := map[string]string{"protected_ref": q(ref(1)), "epoch": "7", "authority_watermark": q("42"), "quota_bytes": "NULL", "pending_duration_ms": "NULL",
			"as_of_ns": "1000", "valid_until_ns": "2000", "expires_at_ns": "NULL", "up_bytes": "1", "down_bytes": "2", "observed_at_ns": "1000", "reporters": js(arr(e1))}
		for k, v := range over {
			if _, ok := row[k]; !ok {
				t.Fatalf("unknown column %s", k)
			}
			row[k] = v
		}
		vs := make([]string, len(cols))
		for i, c := range cols {
			vs[i] = row[c]
		}
		return "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(vs, ", ") + ");"
	}
	with := func(k, v string) map[string]string { return map[string]string{k: v} }

	// Negative cases: base row plus one defect. The base ref is never stored until the control below.
	decimals := []string{q(""), q("00"), q("01"), q("-1"), q("+1"), q("1.0"), q("1e3"), q(" 1"), q("1 "), q("0x1"), q("abc"), q("１"), q("٣"), q("1_0"), q("-0"),
		`E'1\n'`, `E'\n1'`, `E'1\t'`, `'1' || chr(11)`, `'1' || chr(8232)`}
	for _, d := range decimals {
		reject("authority_watermark", ins(with("authority_watermark", d)), "")
		reject("quota_bytes", ins(with("quota_bytes", d)), "")
		reject("pending_duration_ms", ins(with("pending_duration_ms", d)), "")
	}
	reject("quota_bytes zero", ins(with("quota_bytes", q("0"))), "")
	reject("pending_duration_ms zero", ins(with("pending_duration_ms", q("0"))), "")
	reject("pending with expiry", ins(map[string]string{"pending_duration_ms": q("5"), "expires_at_ns": "3000"}), "")
	for _, v := range []string{"-1", maxInt + "0"} {
		reject("epoch", ins(with("epoch", v)), "")
	}
	reject("epoch range", ins(with("epoch", "9223372036854775808")), "out of range")
	nsBad := []string{"-1", "-0.5", q("NaN"), q("Infinity"), q("-Infinity"), "1000.5", "1500.0000000000000000001", overNS}
	for _, v := range nsBad {
		reject("valid_until_ns", ins(with("valid_until_ns", v)), "")
		reject("expires_at_ns", ins(with("expires_at_ns", v)), "")
	}
	for _, v := range []string{"-0.5", "1000.5", "1000.0000000000000000001"} {
		reject("as_of_ns fraction", ins(with("as_of_ns", v)), "")
	}
	reject("as_of_ns max", ins(with("as_of_ns", overNS)), "")
	reject("as_of_ns NaN", ins(with("as_of_ns", q("NaN"))), "")
	reject("as_of_ns Infinity", ins(with("as_of_ns", q("Infinity"))), "")
	reject("as_of_ns negative", ins(map[string]string{"as_of_ns": "-1", "observed_at_ns": "0"}), "")
	reject("valid_until_ns max", ins(with("valid_until_ns", overNS)), "")
	reject("expires_at_ns max", ins(with("expires_at_ns", overNS)), "")
	reject("as_of_ns equals valid_until_ns", ins(with("as_of_ns", "2000")), "")
	reject("as_of_ns after valid_until_ns", ins(with("as_of_ns", "3000")), "")
	reject("valid_until_ns before as_of_ns", ins(with("valid_until_ns", "999")), "")
	reject("expires_at_ns equals as_of_ns", ins(with("expires_at_ns", "1000")), "")
	reject("expires_at_ns before as_of_ns", ins(with("expires_at_ns", "999")), "")
	reject("up_bytes negative", ins(with("up_bytes", "-1")), "")
	reject("down_bytes negative", ins(with("down_bytes", "-1")), "")
	reject("up_bytes range", ins(with("up_bytes", "9223372036854775808")), "out of range")
	reject("sum overflow", ins(map[string]string{"up_bytes": maxInt, "down_bytes": "1"}), "")
	reject("sum overflow halves", ins(map[string]string{"up_bytes": "4611686018427387904", "down_bytes": "4611686018427387904"}), "")
	reject("observed_at_ns negative", ins(with("observed_at_ns", "-1")), "")
	reject("observed_at_ns after as_of_ns", ins(with("observed_at_ns", "1001")), "")
	for _, c := range []string{"protected_ref", "epoch", "authority_watermark", "as_of_ns", "valid_until_ns", "up_bytes", "down_bytes", "observed_at_ns", "reporters"} {
		reject("null "+c, ins(with(c, "NULL")), "not-null constraint")
	}
	for i, s := range []string{`null`, `[]`, `{}`, arr(e1, e1), arr(entry(1, map[string]string{"extra": "1"})), arr(entry(1, map[string]string{"generation": `"1"`})),
		arr(entry(1, map[string]string{"chain": jq(strings.ToUpper(uu(4, 1)))})), arr(entry(1, map[string]string{"min_ack": "0"})),
		arr(entry(1, map[string]string{"generation": "1.5"})), arr(entry(1, map[string]string{"min_ack": "100.5"}))} {
		reject(fmt.Sprintf("roster %d", i), ins(with("reporters", js(s))), "")
	}
	reject("unknown ref", ins(with("protected_ref", q(ref(99)))), "violates foreign key constraint")
	if pg.must(t, db, snapshot) != "0|" {
		t.Fatal("rejected rows changed data")
	}

	// Positive rows: zero, far beyond-int64 nanoseconds, exact bounds, multi-reporter roster.
	far := strings.TrimSuffix(maxNS, "9") + "8"
	pg.must(t, db, ins(map[string]string{"protected_ref": q(ref(2)), "quota_bytes": q("1000"), "expires_at_ns": "3000"}))
	pg.must(t, db, ins(map[string]string{"protected_ref": q(ref(3)), "epoch": "0", "authority_watermark": q("0"), "as_of_ns": "0", "valid_until_ns": "1",
		"observed_at_ns": "0", "up_bytes": "0", "down_bytes": "0"}))
	pg.must(t, db, ins(map[string]string{"protected_ref": q(ref(4)), "as_of_ns": far, "valid_until_ns": maxNS, "expires_at_ns": maxNS, "observed_at_ns": maxInt}))
	pg.must(t, db, ins(map[string]string{"protected_ref": q(ref(5)), "quota_bytes": q("10"), "pending_duration_ms": q("5"),
		"reporters": js(arr(e1, entry(1, map[string]string{"incarnation": jq(uu(5, 2)), "generation": "0"}), entry(2, map[string]string{"min_ack": maxInt})))}))
	pg.must(t, db, ins(map[string]string{"protected_ref": q(ref(6)), "epoch": maxInt, "authority_watermark": q("18446744073709551616"),
		"quota_bytes": q("340282366920938463463374607431768211456"), "pending_duration_ms": q("340282366920938463463374607431768211456")}))
	pg.must(t, db, ins(map[string]string{"protected_ref": q(ref(7)), "up_bytes": maxInt, "down_bytes": "0", "as_of_ns": maxInt, "valid_until_ns": "9223372036854775808", "observed_at_ns": maxInt}))
	if got := pg.must(t, db, `SELECT as_of_ns::text || '|' || valid_until_ns::text || '|' || expires_at_ns::text FROM `+table+` WHERE protected_ref = '`+ref(4)+`';`); got != far+"|"+maxNS+"|"+maxNS {
		t.Fatal("far nanosecond values were not stored exactly")
	}
	pg.must(t, db, ins(map[string]string{"protected_ref": q(ref(10)), "reporters": js(arr(entry(1, map[string]string{"generation": "1.0", "min_ack": "1e2"})))}))
	// Control: the unchanged base row was acceptable all along, so each rejection above came from its own defect.
	pg.must(t, db, ins(nil))
	reject("duplicate ref", ins(with("epoch", "8")), "duplicate key")
	if pg.must(t, db, `SELECT count(*) FROM `+table+`;`) != "8" {
		t.Fatal("unexpected row count")
	}
	populated := pg.must(t, db, snapshot)

	// UPDATE, DELETE and TRUNCATE are refused even when matching nothing.
	for _, stmt := range []string{
		`UPDATE ` + table + ` SET epoch = epoch;`, `UPDATE ` + table + ` SET epoch = 1 WHERE false;`,
		`DELETE FROM ` + table + `;`, `DELETE FROM ` + table + ` WHERE false;`,
		`TRUNCATE ` + table + `;`, `TRUNCATE ONLY ` + table + ` RESTART IDENTITY CASCADE;`,
	} {
		reject(stmt[:6], stmt, "immutable publication")
		if pg.must(t, db, snapshot) != populated {
			t.Fatalf("%s changed data", stmt[:6])
		}
	}

	// No PUBLIC access and no grants; later service grants below are test setup only.
	pg.must(t, db, `CREATE ROLE e08_usage_none NOLOGIN; CREATE ROLE e08_usage_rw NOLOGIN; CREATE ROLE e08_usage_ro NOLOGIN;`)
	if got := pg.must(t, db, `SELECT has_schema_privilege('e08_usage_none', 'fleet_feed', 'USAGE, CREATE'),
has_table_privilege('e08_usage_none', '`+table+`', 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER'),
has_any_column_privilege('e08_usage_none', '`+table+`', 'SELECT, INSERT, UPDATE, REFERENCES'),
(SELECT coalesce(bool_or(has_function_privilege('e08_usage_none', p.oid, 'EXECUTE')), false) FROM pg_proc p WHERE p.pronamespace = 'fleet_feed'::regnamespace);`); got != "f|f|f|f" {
		t.Fatalf("PUBLIC has access: %s", got)
	}
	if got := pg.must(t, db, `SELECT
(SELECT count(*) FROM pg_namespace n, aclexplode(n.nspacl) a WHERE n.nspname = 'fleet_feed' AND a.grantee <> n.nspowner) +
(SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a WHERE c.relnamespace = 'fleet_feed'::regnamespace AND a.grantee <> c.relowner) +
(SELECT count(*) FROM pg_proc p, aclexplode(p.proacl) a WHERE p.pronamespace = 'fleet_feed'::regnamespace AND a.grantee <> p.proowner);`); got != "0" {
		t.Fatalf("migration granted access to non-owners: %s", got)
	}
	if pg.must(t, db, `SELECT count(*) FROM pg_proc WHERE pronamespace = 'fleet_feed'::regnamespace AND prosecdef;`) != "0" {
		t.Fatal("E08 functions must not be SECURITY DEFINER")
	}
	pg.wantError(t, db, `SET ROLE e08_usage_none; SELECT count(*) FROM `+table+`;`, "permission denied")
	pg.wantError(t, db, `SET ROLE e08_usage_none; `+ins(with("protected_ref", q(ref(8)))), "permission denied")
	pg.must(t, db, `GRANT USAGE ON SCHEMA fleet_feed TO e08_usage_rw, e08_usage_ro;
GRANT INSERT, SELECT ON `+table+` TO e08_usage_rw; GRANT SELECT ON `+table+` TO e08_usage_ro;
GRANT EXECUTE ON FUNCTION `+validator+` TO e08_usage_rw;`)
	pg.must(t, db, `SET ROLE e08_usage_rw; `+ins(with("protected_ref", q(ref(8)))))
	for _, stmt := range []string{`UPDATE ` + table + ` SET epoch = 1;`, `DELETE FROM ` + table + `;`, `TRUNCATE ` + table + `;`} {
		pg.wantError(t, db, `SET ROLE e08_usage_rw; `+stmt, "permission denied")
	}
	pg.wantError(t, db, `SET ROLE e08_usage_ro; `+ins(with("protected_ref", q(ref(9)))), "permission denied")
	if pg.must(t, db, `SET ROLE e08_usage_ro; SELECT count(*) FROM `+table+`;`) != "9" {
		t.Fatal("reader role cannot read the inserted rows")
	}
	populated = pg.must(t, db, snapshot)

	// Rerun keeps ledger and data; the previous bootstrap refuses the newer state.
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || pg.must(t, db, snapshot) != populated {
		t.Fatal("rerun changed history or usage rows")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 301")
	if pg.must(t, db, history) != after || pg.must(t, db, snapshot) != populated {
		t.Fatal("refused downgrade changed history or usage rows")
	}

	// A pre-existing unregistered object is neither adopted nor modified.
	other := pg.createDB(t, "fleet_upgrade_usage_anchor_foreign")
	pg.must(t, other, previous)
	pg.must(t, other, `CREATE TABLE fleet_feed.published_usage (id int);`)
	otherHistory := pg.must(t, other, history)
	pg.wantError(t, other, script, "already exists")
	if pg.must(t, other, history) != otherHistory ||
		pg.must(t, other, `SELECT to_regprocedure('`+validator+`') IS NULL AND (SELECT count(*) FROM pg_attribute WHERE attrelid = '`+table+`'::regclass AND attnum > 0) = 1;`) != "t" {
		t.Fatal("0301 modified a pre-existing object")
	}
}
