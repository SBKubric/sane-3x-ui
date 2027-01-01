package migrations

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// checkBearerUpgrade applies E08 version 302 (bearer directory) on top of the
// exact previous plan (through 301) with a populated publication and a nonzero
// spent ledger. Every value is synthetic. Failures report only a label and the
// first PostgreSQL ERROR text cut before any quoted value; never rows, keys or
// statements.
func checkBearerUpgrade(t *testing.T, rawPG postgresTest, plan []Migration, script string) {
	t.Helper()
	pg := usageDB{rawPG}
	if len(plan) != 12 || plan[9].Version != 300 || plan[10].Version != 301 || plan[11].Version != 302 {
		t.Fatal("expected the registered plan to end with E08 versions 300, 301 and 302")
	}
	const table = "fleet_feed.bearer_credential"
	db := pg.createDB(t, "fleet_upgrade_bearer")
	previous := fixtureScript(t, plan[:11]...)
	pg.must(t, db, previous)

	// Nonzero spent ledger (E07) and one publication row (E08 0300).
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
	pg.must(t, db, `INSERT INTO fleet_feed.published_projection VALUES
('e8000000-0000-4000-8000-000000000001', 'e8000000-0000-4000-8000-000000000011', '0', 'app/json', '1', 'bearer-seed-obj', 'e8000000-0000-4000-8000-000000000021');`)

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
	if !strings.HasPrefix(state, "100|10|30|0|10|f|1|1#1|") || pg.must(t, db, absent) != "t" {
		t.Fatal("unexpected starting state")
	}
	relBefore, fnBefore := pg.must(t, db, relations), pg.must(t, db, functions)

	// A failure after the DDL rolls back objects and ledger row.
	broken := append([]Migration(nil), plan...)
	broken[11].SQL += "\nSELECT 1 / 0;"
	pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
	if pg.must(t, db, history) != before || pg.must(t, db, absent) != "t" || seeded() != state ||
		pg.must(t, db, relations) != relBefore || pg.must(t, db, functions) != fnBefore {
		t.Fatal("failed 0302 left objects, ledger or data changes")
	}

	// Retry succeeds with exactly one new history row; repeat is a no-op.
	pg.must(t, db, script)
	after := pg.must(t, db, history)
	added, ok := strings.CutPrefix(after, before+"\n")
	if !ok || strings.Contains(added, "\n") || !strings.HasPrefix(added, fmt.Sprintf("302|%x|", sha256.Sum256([]byte(plan[11].SQL)))) {
		t.Fatal("expected exactly one new 302 history row and unchanged prior rows")
	}
	if seeded() != state {
		t.Fatal("upgrade changed the publication, usage or spent ledger")
	}
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || seeded() != state {
		t.Fatal("repeat changed history or data")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 302")
	if pg.must(t, db, history) != after || seeded() != state {
		t.Fatal("refused downgrade changed history or data")
	}
	if pg.must(t, db, relations) != "3" || pg.must(t, db, `SELECT count(*) FROM `+table+`;`) != "0" {
		t.Fatal("upgrade must add exactly one empty relation to fleet_feed")
	}

	// Shape: columns, keys, partial unique indexes, history indexes, triggers.
	const wantCols = "account_id:uuid:true:-,bearer_revision:text:true:C,digest:bytea:true:-,revoked:boolean:true:-,subscription_id:uuid:true:-"
	if got := pg.must(t, db, `SELECT string_agg(a.attname::text || ':' || format_type(a.atttypid, NULL)::text || ':' || a.attnotnull::text
|| ':' || coalesce(co.collname::text, '-'), ',' ORDER BY a.attname)
FROM pg_attribute a LEFT JOIN pg_collation co ON co.oid = a.attcollation AND a.attcollation <> 0
WHERE a.attrelid = '`+table+`'::regclass AND a.attnum > 0 AND NOT a.attisdropped;`); got != wantCols {
		t.Fatalf("unexpected columns: %s", got)
	}
	const keyCols = `(SELECT string_agg(a.attname::text, ',' ORDER BY k.ord) FROM unnest(i.indkey) WITH ORDINALITY AS k(n, ord)
    JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.n)`
	if got := pg.must(t, db, `SELECT (SELECT count(*) FROM pg_index i WHERE i.indrelid = '`+table+`'::regclass AND i.indisprimary AND `+keyCols+` = 'digest')::text || '|' ||
(SELECT count(*) FROM pg_index i WHERE i.indrelid = '`+table+`'::regclass AND i.indisunique AND NOT i.indisprimary AND i.indpred IS NULL AND `+keyCols+` = 'subscription_id,bearer_revision')::text || '|' ||
(SELECT count(*) FROM pg_constraint WHERE conrelid = '`+table+`'::regclass AND contype = 'f')::text;`); got != "1|1|0" {
		t.Fatalf("unexpected keys: %s", got)
	}
	for name, col := range map[string]string{"bearer_live_subscription": "subscription_id", "bearer_live_account": "account_id"} {
		if pg.must(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'fleet_feed' AND tablename = 'bearer_credential' AND indexname = '`+name+`'
AND indexdef LIKE 'CREATE UNIQUE INDEX%' AND indexdef LIKE '%(`+col+`) WHERE%' AND indexdef LIKE '%NOT revoked%';`) != "1" {
			t.Fatalf("missing partial unique index %s", name)
		}
	}
	if pg.must(t, db, `SELECT count(*) FILTER (WHERE indexdef LIKE '%(subscription_id, %octet_length(bearer_revision), bearer_revision)%')::text || '|' ||
count(*) FILTER (WHERE indexdef LIKE '%(account_id, subscription_id)%')::text
FROM pg_indexes WHERE schemaname = 'fleet_feed' AND tablename = 'bearer_credential';`) != "1|1" {
		t.Fatal("missing history indexes")
	}
	if got := pg.must(t, db, `SELECT (count(*) FILTER (WHERE tgtype & 1 = 1) > 0)::text || '|' || (count(*) FILTER (WHERE tgtype & 1 = 0) > 0)::text || '|' ||
bool_and(tgenabled = 'O')::text || '|' || bool_and(tgtype & 2 = 2)::text || '|' ||
(SELECT bool_and(NOT prosecdef AND proconfig IS NOT NULL AND proconfig::text LIKE '%search_path=%') FROM pg_proc WHERE pronamespace = 'fleet_feed'::regnamespace AND prorettype = 'trigger'::regtype)::text
FROM pg_trigger WHERE tgrelid = '`+table+`'::regclass AND NOT tgisinternal;`); got != "true|true|true|true|true" {
		t.Fatalf("unexpected triggers: %s", got)
	}

	// Rows. Every value is a SQL expression; each negative case starts from a
	// fresh row that the control below proves acceptable, then adds one defect.
	q := func(s string) string { return "'" + s + "'" }
	uu := func(n int) string { return fmt.Sprintf("e3000000-0000-4000-8000-%012d", n) }
	dg := func(n int) string { return fmt.Sprintf("decode('%064x','hex')", n) }
	type cred struct{ dig, acct, sub, rev string }
	fresh := func(n int) cred { return cred{dg(n), q(uu(1000 + n)), q(uu(2000 + n)), q("1")} }
	ins := func(c cred) string {
		return "INSERT INTO " + table + " (digest, account_id, subscription_id, bearer_revision) VALUES (" +
			strings.Join([]string{c.dig, c.acct, c.sub, c.rev}, ", ") + ");"
	}
	revoke := func(c cred) string { return "UPDATE " + table + " SET revoked = true WHERE digest = " + c.dig + ";" }
	scalar := func(sql string) string { t.Helper(); return pg.must(t, db, sql) }
	snap := func() string {
		return scalar(`SELECT count(*)::text || '|' || coalesce(md5(string_agg(t::text, ';' ORDER BY t::text)), '') FROM ` + table + ` AS t;`)
	}
	reject := func(label, sql, want string, notWant ...string) {
		t.Helper()
		_, err := pg.query(db, sql)
		if err == nil {
			t.Fatalf("%s: unexpectedly accepted", label)
		}
		full := usageFirstError(err)
		bad := !strings.Contains(full, want)
		for _, n := range notWant {
			bad = bad || strings.Contains(full, n)
		}
		if bad {
			t.Fatalf("%s: wrong guard: %s", label, usageErrorLine(err))
		}
	}
	const check, dupKey, notNull, syntax = "violates check constraint", "duplicate key", "not-null constraint", "invalid input syntax"
	live := []string{"bearer_live_subscription", "bearer_live_account"}

	// Control: accepted, revoked defaults to false.
	c1 := fresh(1)
	pg.must(t, db, ins(c1))
	if scalar(`SELECT revoked::text FROM `+table+` WHERE digest = `+c1.dig+`;`) != "false" {
		t.Fatal("revoked must default to false")
	}
	n := 10
	with := func(mut func(*cred)) string { n++; c := fresh(n); mut(&c); return ins(c) }

	// Digest length is exactly 32.
	for _, l := range []int{0, 1, 31, 33, 64} {
		reject("digest length", with(func(c *cred) { c.dig = fmt.Sprintf("decode(repeat('ab',%d),'hex')", l) }), check, dupKey, notNull)
	}
	pg.must(t, db, with(func(c *cred) { c.dig = "decode(repeat('00',32),'hex')" }))
	// Every column is NOT NULL.
	for i := range 4 {
		reject("null column", with(func(c *cred) { *[]*string{&c.dig, &c.acct, &c.sub, &c.rev}[i] = "NULL" }), notNull)
	}
	// UUIDs: C0 version/variant after normalization; same IDs refused.
	for _, bad := range []string{"00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff",
		"e3000000-0000-0000-8000-000000000001", "e3000000-0000-9000-8000-000000000001", "e3000000-0000-f000-8000-000000000001",
		"e3000000-0000-4000-0000-000000000001", "e3000000-0000-4000-7000-000000000001",
		"e3000000-0000-4000-c000-000000000001", "e3000000-0000-4000-f000-000000000001"} {
		reject("account uuid", with(func(c *cred) { c.acct = q(bad) }), check, dupKey)
		reject("subscription uuid", with(func(c *cred) { c.sub = q(bad) }), check, dupKey)
	}
	for _, bad := range []string{"not-a-uuid", ""} {
		reject("account uuid syntax", with(func(c *cred) { c.acct = q(bad) }), syntax)
		reject("subscription uuid syntax", with(func(c *cred) { c.sub = q(bad) }), syntax)
	}
	reject("same ids", with(func(c *cred) { c.sub = c.acct }), check, dupKey, notNull)
	reject("same ids uppercase", with(func(c *cred) { c.acct = q(strings.ToUpper(uu(5001))); c.sub = q(uu(5001)) }), check, dupKey)
	for _, good := range []string{"e3000000-0000-1000-8000-0000000000a1", "e3000000-0000-8000-b000-0000000000a2", "E3000000-0000-4000-A000-0000000000A4"} {
		pg.must(t, db, with(func(c *cred) { c.acct = q(good) }))
	}
	if scalar(`SELECT count(*) FROM `+table+` WHERE account_id::text = 'e3000000-0000-4000-a000-0000000000a4';`) != "1" {
		t.Fatal("uppercase UUID input was not normalized")
	}
	// Canonical unsigned decimal, no bound.
	for _, bad := range []string{"", "00", "01", "-1", "+1", "1.0", "1e3", " 1", "1 ", "0x1", "abc", "１", "٣", "1_0", "-0"} {
		reject("revision decimal", with(func(c *cred) { c.rev = q(bad) }), check, dupKey)
	}
	for _, expr := range []string{`E'1\n'`, `E'\n1'`, `E'1\t'`, `'1' || chr(11)`, `'1' || chr(8232)`} {
		reject("revision control", with(func(c *cred) { c.rev = expr }), check, dupKey)
	}
	for _, good := range []string{q("0"), q("9"), q("10"), q("18446744073709551616"), `'1' || repeat('0', 300)`} {
		pg.must(t, db, with(func(c *cred) { c.rev = good }))
	}

	// Uniqueness guards, each isolated: all other keys are fresh.
	reject("duplicate digest", with(func(c *cred) { c.dig = c1.dig }), dupKey, live...)
	sameSub := with(func(c *cred) { c.sub = c1.sub; c.rev = q("2") })
	reject("second live credential in subscription", sameSub, "bearer_live_subscription")
	sameAcct := with(func(c *cred) { c.acct = c1.acct })
	reject("second live credential for account", sameAcct, "bearer_live_account")
	// Duplicate (subscription, revision) with the older row revoked, so only that key can fail.
	r1 := fresh(101)
	pg.must(t, db, ins(r1))
	pg.must(t, db, revoke(r1))
	reject("duplicate revision same account", ins(cred{dg(102), r1.acct, r1.sub, r1.rev}), dupKey, live...)
	reject("duplicate revision other account", ins(cred{dg(103), q(uu(3103)), r1.sub, r1.rev}), dupKey, live...)
	// Allowed: new unique generation after revoke; 9 then 10 is plain data here.
	g2 := cred{dg(104), r1.acct, r1.sub, q("9")}
	pg.must(t, db, ins(g2))
	reject("second live after new generation", ins(cred{dg(105), r1.acct, r1.sub, q("10")}), "bearer_live_")
	pg.must(t, db, revoke(g2))
	pg.must(t, db, ins(cred{dg(105), r1.acct, r1.sub, q("10")}))
	if scalar(`SELECT count(*) FILTER (WHERE NOT revoked)::text || '|' || count(*)::text FROM `+table+` WHERE subscription_id = `+r1.sub+`;`) != "1|3" {
		t.Fatal("expected one live credential among three generations")
	}

	// Revocation changes only revoked; everything else is immutable.
	p := fresh(120)
	pg.must(t, db, ins(p))
	const other = `encode(digest,'hex') || '|' || account_id::text || '|' || subscription_id::text || '|' || bearer_revision`
	otherBefore := scalar(`SELECT ` + other + ` FROM ` + table + ` WHERE digest = ` + p.dig + `;`)
	pg.must(t, db, revoke(p))
	if scalar(`SELECT `+other+` || '|' || revoked::text FROM `+table+` WHERE digest = `+p.dig+`;`) != otherBefore+"|true" {
		t.Fatal("revocation changed more than revoked")
	}
	lv, rv := fresh(121), fresh(122)
	pg.must(t, db, ins(lv))
	pg.must(t, db, ins(rv))
	pg.must(t, db, revoke(rv))
	populated := snap()
	refuse := func(label, stmt string) {
		t.Helper()
		reject(label, stmt, "immutable bearer credential")
		if snap() != populated {
			t.Fatalf("%s changed data", label)
		}
	}
	on := func(c cred) string { return " WHERE digest = " + c.dig + ";" }
	up := func(set string, c cred) string { return "UPDATE " + table + " SET " + set + on(c) }
	refuse("un-revoke", up("revoked = false", rv))
	refuse("revoked again", up("revoked = true", rv))
	refuse("no-op live", up("revoked = revoked", lv))
	refuse("no-op revoked", up("revoked = revoked", rv))
	for _, ch := range []string{"digest = " + dg(7001), "account_id = " + q(uu(7002)), "subscription_id = " + q(uu(7003)), "bearer_revision = '7'"} {
		refuse("edit live "+strings.SplitN(ch, " ", 2)[0], up(ch, lv))
		refuse("edit revoked "+strings.SplitN(ch, " ", 2)[0], up(ch, rv))
		refuse("revoke with "+strings.SplitN(ch, " ", 2)[0], up("revoked = true, "+ch, lv))
	}
	refuse("delete live", "DELETE FROM "+table+on(lv))
	refuse("delete revoked", "DELETE FROM "+table+on(rv))
	refuse("delete all", "DELETE FROM "+table+";")
	refuse("truncate", "TRUNCATE "+table+";")
	refuse("truncate cascade", "TRUNCATE ONLY "+table+" RESTART IDENTITY CASCADE;")

	// No PUBLIC access and no migration grants; functions are not SECURITY DEFINER.
	pg.must(t, db, `CREATE ROLE e08_bearer_none NOLOGIN; CREATE ROLE e08_bearer_rw NOLOGIN;`)
	if got := pg.must(t, db, `SELECT has_schema_privilege('e08_bearer_none', 'fleet_feed', 'USAGE, CREATE'),
has_table_privilege('e08_bearer_none', '`+table+`', 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER'),
has_any_column_privilege('e08_bearer_none', '`+table+`', 'SELECT, INSERT, UPDATE, REFERENCES'),
(SELECT coalesce(bool_or(has_function_privilege('e08_bearer_none', p.oid, 'EXECUTE')), false) FROM pg_proc p WHERE p.pronamespace = 'fleet_feed'::regnamespace);`); got != "f|f|f|f" {
		t.Fatalf("PUBLIC has access: %s", got)
	}
	if got := pg.must(t, db, `SELECT
(SELECT count(*) FROM pg_namespace n, aclexplode(n.nspacl) a WHERE n.nspname = 'fleet_feed' AND a.grantee <> n.nspowner) +
(SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a WHERE c.relnamespace = 'fleet_feed'::regnamespace AND a.grantee <> c.relowner) +
(SELECT count(*) FROM pg_proc p, aclexplode(p.proacl) a WHERE p.pronamespace = 'fleet_feed'::regnamespace AND a.grantee <> p.proowner) +
(SELECT count(*) FROM pg_proc WHERE pronamespace = 'fleet_feed'::regnamespace AND prosecdef);`); got != "0" {
		t.Fatalf("migration granted access or added SECURITY DEFINER: %s", got)
	}
	pg.wantError(t, db, `SET ROLE e08_bearer_none; SELECT count(*) FROM `+table+`;`, "permission denied")
	pg.wantError(t, db, `SET ROLE e08_bearer_none; `+ins(fresh(900)), "permission denied")
	pg.must(t, db, `GRANT USAGE ON SCHEMA fleet_feed TO e08_bearer_rw; GRANT INSERT, SELECT ON `+table+` TO e08_bearer_rw;`)
	pg.must(t, db, `SET ROLE e08_bearer_rw; `+ins(fresh(901)))
	for _, stmt := range []string{"UPDATE " + table + " SET revoked = true;", "DELETE FROM " + table + ";", "TRUNCATE " + table + ";"} {
		pg.wantError(t, db, `SET ROLE e08_bearer_rw; `+stmt, "permission denied")
	}
	populated = snap()

	// Rerun keeps ledger and data; the previous bootstrap still refuses the newer state.
	pg.must(t, db, script)
	if pg.must(t, db, history) != after || snap() != populated || seeded() != state {
		t.Fatal("rerun changed history or data")
	}
	pg.wantError(t, db, previous, "unknown applied fleet_core migration 302")
	if pg.must(t, db, history) != after || snap() != populated || seeded() != state {
		t.Fatal("refused downgrade changed history or data")
	}
}
