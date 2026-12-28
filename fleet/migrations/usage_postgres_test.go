package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
)

func TestPostgres17Usage(t *testing.T) {
	if os.Getenv("FLEET_TEST_POSTGRES") != "1" {
		t.Skip("set FLEET_TEST_POSTGRES=1 for the disposable PostgreSQL 17 fixture")
	}
	pg := startPostgres17(t)
	db := pg.createDB(t, "fleet_usage")
	open := func(t *testing.T) (*sql.DB, *pgstore.Store) {
		t.Helper()
		pool := sql.OpenDB(usageFixtureConnector{fixtureConnector{pg, db}})
		t.Cleanup(func() { _ = pool.Close() })
		return pool, pgstore.New(pool)
	}
	applyFile := func(path, end string) {
		t.Helper()
		script, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		pg.must(t, db, "BEGIN;\n"+string(script)+"\n"+end+";")
	}
	applyFile("e07/0200_create_accounting.sql", "COMMIT")

	const epoch uint64 = 8
	now := time.Date(2026, 12, 24, 11, 0, 0, 123, time.UTC)
	issuer := func(i int) accounting.Issuer {
		return accounting.Issuer{Chain: escrowID(800), Node: escrowID(810 + i), Assignment: escrowID(820 + i), Incarnation: escrowID(830 + i), Generation: 9}
	}
	seed := func(t *testing.T, s *pgstore.Store, sub string, quota, spent uint64) {
		t.Helper()
		if err := s.Open(t.Context(), sub, epoch, accounting.Quota{Bytes: quota}, spent); err != nil {
			t.Fatal(err)
		}
	}
	claimScope := func(sub string, quota uint64, iss accounting.Issuer) pgstore.ClaimScope {
		return pgstore.ClaimScope{Issuer: iss, Policy: accounting.Policy{Subscription: sub, Epoch: epoch, Quota: accounting.Quota{Bytes: quota}, AllowClaims: true}}
	}
	claim := func(t *testing.T, s *pgstore.Store, cs pgstore.ClaimScope, key int, bytes uint64, at time.Time) accounting.Receipt {
		t.Helper()
		got, err := s.Claim(t.Context(), cs, accounting.ClaimRequest{Subscription: cs.Policy.Subscription, Epoch: epoch, Key: escrowID(key), Desired: bytes}, at)
		if err != nil || got.Pending || got.Grant.Amount != bytes || got.Grant.ID == "" {
			t.Fatalf("claim amount %d: %+v, %v", bytes, got, err)
		}
		return got.Grant
	}
	scope := func(iss accounting.Issuer, bindings map[string]string) pgstore.UsageScope {
		out := pgstore.UsageScope{Issuer: iss, Bindings: make(map[string]pgstore.UsageBinding)}
		for local, sub := range bindings {
			out.Bindings[local] = pgstore.UsageBinding{Subscription: sub, Epochs: []uint64{epoch}}
		}
		return out
	}
	event := func(seq uint64, g accounting.Receipt, local string, up, down uint64, at time.Time) accounting.Event {
		return accounting.Event{Seq: seq, Subscription: g.Subscription, LocalCredential: local, Epoch: g.Epoch, GrantID: g.ID, Up: up, Down: down, ObservedAt: at}
	}
	batch := func(iss accounting.Issuer, events ...accounting.Event) accounting.Batch {
		return accounting.Batch{Incarnation: iss.Incarnation, FirstSeq: events[0].Seq, Events: events}
	}
	apply := func(t *testing.T, s *pgstore.Store, u pgstore.UsageScope, b accounting.Batch, want uint64, wantErr error) {
		t.Helper()
		if ack, err := s.ApplyUsage(t.Context(), u, b); ack != want || err != wantErr {
			t.Fatalf("ApplyUsage first=%d size=%d = (%d, %v); want (%d, %v)", b.FirstSeq, len(b.Events), ack, err, want, wantErr)
		}
	}
	balance := func(t *testing.T, sub, want string) {
		t.Helper()
		got := pg.must(t, db, fmt.Sprintf(`SELECT quota, spent, reserved, quarantined FROM fleet_accounting.ledger WHERE subscription_id = '%s';`, sub))
		if got != want {
			t.Fatalf("quota|spent|reserved|quarantined = %s; want %s", got, want)
		}
	}
	grantState := func(t *testing.T, g accounting.Receipt, want string) {
		t.Helper()
		got := pg.must(t, db, fmt.Sprintf(`SELECT used, amount - used, quarantined FROM fleet_accounting.byte_grant WHERE id = '%s';`, g.ID))
		if got != want {
			t.Fatalf("grant used|unspent|quarantined = %s; want %s", got, want)
		}
	}
	stream := func(t *testing.T, iss accounting.Issuer, want string) {
		t.Helper()
		got := pg.must(t, db, fmt.Sprintf(`SELECT COALESCE(max(c.ack_seq), -1), count(e.seq)
FROM fleet_accounting.usage_cursor c LEFT JOIN fleet_accounting.usage_event e USING (chain_id, agent_incarnation)
WHERE c.chain_id = '%s' AND c.agent_incarnation = '%s';`, iss.Chain, iss.Incarnation))
		if got != want {
			t.Fatalf("cursor|event rows = %s; want %s", got, want)
		}
	}

	// Upgrade a populated 0200 schema. This test deliberately exercises the
	// exact migration files; the registrar's bootstrap/upgrade is separate.
	pool, store := open(t)
	sub, iss := escrowID(850), issuer(1)
	seed(t, store, sub, 10, 1)
	cs := claimScope(sub, 10, iss)
	old := claim(t, store, cs, 860, 4, now)
	applyFile("e07/0201_usage.sql", "ROLLBACK")
	if got := pg.must(t, db, `SELECT to_regclass('fleet_accounting.usage_event') IS NULL,
    NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'fleet_accounting.byte_grant'::regclass AND attname = 'used' AND NOT attisdropped);`); got != "t|t" {
		t.Fatalf("0201 rollback left DDL behind: %s", got)
	}
	applyFile("e07/0201_usage.sql", "COMMIT")
	if got := pg.must(t, db, `SELECT string_agg(proname, ',' ORDER BY proname) FROM pg_proc p
WHERE p.oid IN ('fleet_accounting.quarantine_expired(uuid,bigint,bigint)'::regprocedure,
    'fleet_accounting.apply_usage(uuid,uuid,uuid,bigint,uuid,bigint,jsonb)'::regprocedure)
AND NOT p.prosecdef AND p.proisstrict AND p.proconfig = ARRAY['search_path=pg_catalog, pg_temp']
AND NOT EXISTS (SELECT 1 FROM aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) a WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE');`); got != "apply_usage,quarantine_expired" {
		t.Fatalf("unexpected E07 invoker, search_path or PUBLIC ACL: %q", got)
	}
	grantState(t, old, "0|4|f")

	t.Run("partial_and_full_use_then_late_authorized_replay", func(t *testing.T) {
		gFull := claim(t, store, cs, 861, 3, now)
		gHeld := claim(t, store, cs, 862, 2, now.Add(time.Minute))
		const local = "local-µ\x00'"
		u := scope(iss, map[string]string{local: sub, "alias": sub})
		e1 := event(1, old, local, 2, 0, old.NotBefore)
		e2 := event(2, gFull, local, 2, 1, now)
		apply(t, store, u, batch(iss, e1, e2), 2, nil)
		balance(t, sub, "10|6|4|0")
		grantState(t, old, "2|2|f")
		grantState(t, gFull, "3|0|f")
		stream(t, iss, "2|2")

		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
		_, fresh := open(t)
		pg.must(t, db, fmt.Sprintf(`CREATE FUNCTION fleet_accounting.fixture_quarantine_grant_missing() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id = '%s' AND NEW.quarantined THEN RETURN NULL; END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER fixture_quarantine_grant_missing BEFORE UPDATE OF quarantined ON fleet_accounting.byte_grant
FOR EACH ROW EXECUTE FUNCTION fleet_accounting.fixture_quarantine_grant_missing();`, old.ID))
		if err := fresh.QuarantineExpired(t.Context(), sub, epoch, old.NotAfter); err != accounting.ErrUnavailable {
			t.Fatalf("skipped grant quarantine write: %v", err)
		}
		balance(t, sub, "10|6|4|0")
		grantState(t, old, "2|2|f")
		grantState(t, gFull, "3|0|f")
		pg.must(t, db, `DROP TRIGGER fixture_quarantine_grant_missing ON fleet_accounting.byte_grant;`)
		for range 2 {
			if err := fresh.QuarantineExpired(t.Context(), sub, epoch, old.NotAfter); err != nil {
				t.Fatal(err)
			}
			balance(t, sub, "10|6|2|2")
			grantState(t, old, "2|2|t")
			grantState(t, gFull, "3|0|t")
			grantState(t, gHeld, "0|2|f")
		}
		inside := old.NotAfter.Add(-time.Nanosecond)
		for _, bad := range []accounting.Event{
			event(3, old, local, 1, 0, old.NotAfter),                        // exclusive end
			event(3, old, local, 1, 0, old.NotBefore.Add(-time.Nanosecond)), // inclusive start
			event(3, old, local, 3, 0, inside),                              // cannot take sibling's bytes
			event(4, old, local, 1, 0, inside),                              // gap
		} {
			apply(t, fresh, u, batch(iss, bad), 0, accounting.ErrConflict)
			balance(t, sub, "10|6|2|2")
			stream(t, iss, "2|2")
		}
		e3 := event(3, old, local, 0, 1, inside)
		e4 := event(4, gFull, local, 0, 0, inside)
		apply(t, fresh, u, batch(iss, e2, e3, e4), 4, nil) // replay prefix plus new suffix
		apply(t, fresh, u, batch(iss, e1), 4, nil)         // highest durable ACK, not last supplied
		apply(t, fresh, u, batch(iss, e1, e2, e3, e4), 4, nil)
		for _, changed := range []accounting.Event{
			event(2, gFull, local, 1, 2, now),                      // same total, different directions
			event(2, gFull, "alias", 2, 1, now),                    // a different but authorized local ID
			event(2, gFull, local, 2, 1, now.Add(time.Nanosecond)), // same microsecond, different sample
			event(2, old, local, 2, 1, now),                        // a different but correctly scoped grant
		} {
			apply(t, fresh, u, batch(iss, e1, changed, e3), 0, accounting.ErrConflict)
		}
		if got := claim(t, fresh, cs, 860, 4, now.Add(5*time.Hour)); got != old {
			t.Fatalf("original 0200 receipt changed: %+v; want %+v", got, old)
		}
		if got, err := fresh.Claim(t.Context(), cs, accounting.ClaimRequest{Subscription: sub, Epoch: epoch, Key: escrowID(863), Desired: 1}, now.Add(5*time.Hour)); err != nil || got != (accounting.ClaimResult{Pending: true}) {
			t.Fatalf("expiry released finite capacity: %+v, %v", got, err)
		}
		balance(t, sub, "10|7|2|1")
		grantState(t, old, "3|1|t")
		grantState(t, gFull, "3|0|t")
		grantState(t, gHeld, "0|2|f")
		stream(t, iss, "4|4")
		if got := pg.must(t, db, fmt.Sprintf(`SELECT seq, subscription_id, encode(local_id, 'hex'), epoch, grant_id, up_bytes, down_bytes, observed_at_ns
FROM fleet_accounting.usage_event WHERE chain_id = '%s' AND agent_incarnation = '%s' AND seq = 3;`, iss.Chain, iss.Incarnation)); got != fmt.Sprintf("3|%s|%x|8|%s|0|1|%d", sub, local, old.ID, inside.UnixNano()) {
			t.Fatalf("event fields were not stored exactly: %s", got)
		}
	})

	t.Run("scope_and_grant_fences_before_replay", func(t *testing.T) {
		_, s := open(t)
		a, b, x, y := escrowID(851), escrowID(852), issuer(2), issuer(3)
		seed(t, s, a, 16, 0)
		seed(t, s, b, 5, 0)
		g := claim(t, s, claimScope(a, 16, x), 864, 2, now)
		foreign := claim(t, s, claimScope(a, 16, y), 865, 5, now)
		remote := claim(t, s, claimScope(b, 5, x), 866, 3, now)
		replacement := x
		replacement.Generation++
		replacement.Incarnation = escrowID(899)
		newGrant := claim(t, s, claimScope(a, 16, replacement), 867, 2, now)
		u := scope(x, map[string]string{"a": a})
		e := event(1, g, "a", 1, 0, now)
		apply(t, s, u, batch(x, e), 1, nil)
		apply(t, s, scope(x, nil), batch(x, e), 0, accounting.ErrScope)
		for _, denied := range []string{b, escrowID(898)} {
			changed := e
			changed.Subscription = denied
			apply(t, s, u, batch(x, changed), 0, accounting.ErrScope)
		}
		altered := x
		altered.Node = y.Node
		apply(t, s, scope(altered, map[string]string{"a": a}), batch(altered, e), 0, accounting.ErrScope)
		altered = x
		altered.Assignment = y.Assignment
		apply(t, s, scope(altered, map[string]string{"a": a}), batch(altered, e), 0, accounting.ErrStale)
		altered = x
		altered.Generation++
		apply(t, s, scope(altered, map[string]string{"a": a}), batch(altered, e), 0, accounting.ErrStale)
		altered = x
		altered.Chain = escrowID(896)
		apply(t, s, scope(altered, map[string]string{"a": a}), batch(altered, e), 0, accounting.ErrScope)
		stream(t, altered, "-1|0")
		for _, wrong := range []string{foreign.ID, remote.ID, escrowID(897)} {
			changed := e
			changed.GrantID = wrong
			apply(t, s, u, batch(x, changed), 0, accounting.ErrScope)
		}
		staleEpoch := e
		staleEpoch.Epoch++
		u.Bindings["a"] = pgstore.UsageBinding{Subscription: a, Epochs: []uint64{epoch, epoch + 1}}
		apply(t, s, u, batch(x, staleEpoch), 0, accounting.ErrStale) // binding alone does not override grant epoch
		apply(t, s, u, batch(x, e), 1, nil)                          // explicitly proven original epoch can still replay
		newScope := scope(replacement, map[string]string{"a": a})
		apply(t, s, newScope, batch(x, e), 0, accounting.ErrStale)
		apply(t, s, newScope, batch(replacement, e), 0, accounting.ErrStale) // cannot borrow predecessor's grant
		stream(t, replacement, "-1|0")
		apply(t, s, newScope, batch(replacement, event(1, newGrant, "a", 1, 0, now)), 1, nil)
		stream(t, replacement, "1|1")
		stream(t, x, "1|1")
		balance(t, a, "16|2|7|0")
		balance(t, b, "5|0|3|0")
	})

	t.Run("multi_bucket_rollback_including_missing_writes", func(t *testing.T) {
		_, s := open(t)
		a, b, x := escrowID(853), escrowID(854), issuer(4)
		seed(t, s, a, 3, 0)
		seed(t, s, b, 5, 1)
		g := claim(t, s, claimScope(a, 3, x), 868, 3, now)
		h := claim(t, s, claimScope(b, 5, x), 869, 2, now)
		u := scope(x, map[string]string{"a": a, "b": b})
		e1, e2 := event(1, g, "a", 1, 0, now), event(2, h, "b", 1, 0, now)
		unchanged := func(wantCursor string) {
			t.Helper()
			balance(t, a, "3|0|3|0")
			balance(t, b, "5|1|2|0")
			grantState(t, g, "0|3|f")
			grantState(t, h, "0|2|f")
			stream(t, x, wantCursor)
		}
		apply(t, s, u, batch(x, e1, e2, event(3, g, "a", 3, 0, now)), 0, accounting.ErrConflict)
		unchanged("-1|0")
		pg.must(t, db, fmt.Sprintf(`CREATE FUNCTION fleet_accounting.fixture_usage_missing() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.subscription_id = '%s' AND NEW.seq = 2 THEN
        IF NEW.up_bytes = 0 THEN RAISE EXCEPTION 'fixture-only-usage-error'; END IF;
        RETURN NULL;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER fixture_usage_missing BEFORE INSERT ON fleet_accounting.usage_event
FOR EACH ROW EXECUTE FUNCTION fleet_accounting.fixture_usage_missing();`, b))
		for _, bad := range []accounting.Event{e2, event(2, h, "b", 0, 1, now)} {
			apply(t, s, u, batch(x, e1, bad), 0, accounting.ErrUnavailable)
			unchanged("-1|0")
		}
		pg.must(t, db, `DROP TRIGGER fixture_usage_missing ON fleet_accounting.usage_event;`)
		pg.must(t, db, fmt.Sprintf(`CREATE FUNCTION fleet_accounting.fixture_usage_cursor_missing() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.agent_incarnation = '%s' AND NEW.ack_seq = 2 THEN RETURN NULL; END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER fixture_usage_cursor_missing BEFORE UPDATE OF ack_seq ON fleet_accounting.usage_cursor
FOR EACH ROW EXECUTE FUNCTION fleet_accounting.fixture_usage_cursor_missing();`, x.Incarnation))
		apply(t, s, u, batch(x, e1, e2), 0, accounting.ErrUnavailable)
		unchanged("-1|0")
		pg.must(t, db, `DROP TRIGGER fixture_usage_cursor_missing ON fleet_accounting.usage_cursor;`)
		apply(t, s, u, batch(x, e1, e2), 2, nil)
		balance(t, a, "3|1|2|0")
		balance(t, b, "5|2|1|0")
		grantState(t, g, "1|2|f")
		grantState(t, h, "1|1|f")
		stream(t, x, "2|2")
	})

	t.Run("racing_exact_usage_and_expiry", func(t *testing.T) {
		_, s := open(t)
		a, x := escrowID(855), issuer(5)
		seed(t, s, a, 5, 1)
		g := claim(t, s, claimScope(a, 5, x), 870, 4, now)
		u := scope(x, map[string]string{"a": a})
		b := batch(x, event(1, g, "a", 1, 0, now))
		var acks [2]uint64
		var errs [2]error
		competeOnEscrowTable(t, pg, db, "usage_cursor", "SHARE", "ShareLock", "RowExclusiveLock", func(i int) {
			acks[i], errs[i] = s.ApplyUsage(t.Context(), u, b)
		})
		if acks != [2]uint64{1, 1} || errs != [2]error{} {
			t.Fatalf("racing exact append = %v, %v", acks, errs)
		}
		stream(t, x, "1|1")
		balance(t, a, "5|2|3|0")
		competeForEscrow(t, pg, db, func(i int) {
			if i == 0 {
				acks[i], errs[i] = s.ApplyUsage(t.Context(), u, batch(x, event(2, g, "a", 2, 0, g.NotAfter.Add(-time.Nanosecond))))
			} else {
				errs[i] = s.QuarantineExpired(t.Context(), a, epoch, g.NotAfter)
			}
		})
		if acks[0] != 2 || errs != [2]error{} {
			t.Fatalf("racing usage and expiry = %v, %v", acks, errs)
		}
		stream(t, x, "2|2")
		balance(t, a, "5|4|0|1")
		grantState(t, g, "3|1|t")
	})

	t.Run("reverse_order_batches_from_independent_streams", func(t *testing.T) {
		_, s := open(t)
		a, b := escrowID(856), escrowID(857)
		seed(t, s, a, 5, 1)
		seed(t, s, b, 5, 1)
		issuers := [2]accounting.Issuer{issuer(6), issuer(7)}
		var scopes [2]pgstore.UsageScope
		var batches [2]accounting.Batch
		var grants [2][2]accounting.Receipt
		for i, x := range issuers {
			scopes[i] = scope(x, map[string]string{"a": a, "b": b})
			grants[i] = [2]accounting.Receipt{
				claim(t, s, claimScope(a, 5, x), 871+2*i, 2, now),
				claim(t, s, claimScope(b, 5, x), 872+2*i, 2, now),
			}
			local := [2]string{"a", "b"}
			batches[i] = batch(x, event(1, grants[i][i], local[i], 1, 0, now), event(2, grants[i][1-i], local[1-i], 0, 1, now))
		}
		var acks [2]uint64
		var errs [2]error
		competeForEscrow(t, pg, db, func(i int) {
			acks[i], errs[i] = s.ApplyUsage(t.Context(), scopes[i], batches[i])
		})
		if acks != [2]uint64{2, 2} || errs != [2]error{} {
			t.Fatalf("concurrent reverse-order batches = %v, %v", acks, errs)
		}
		for i, x := range issuers {
			stream(t, x, "2|2")
			for _, g := range grants[i] {
				grantState(t, g, "1|1|f")
			}
		}
		balance(t, a, "5|3|2|0")
		balance(t, b, "5|3|2|0")
	})
}

// The shared fixture uses PostgreSQL 17 psql \bind (no SQL interpolation) on
// the disposable Unix socket. Reuse its transport with an extra projection.
type usageFixtureConnector struct{ fixtureConnector }
type usageFixtureConn struct{ fixtureConn }
type usageFixtureRows struct{ *fixtureRows }

func (c usageFixtureConnector) Connect(context.Context) (driver.Conn, error) {
	return usageFixtureConn{fixtureConn{c.fixtureConnector}}, nil
}

func (c usageFixtureConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	r, err := c.fixtureConn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return usageFixtureRows{r.(*fixtureRows)}, nil
}

func (r usageFixtureRows) Columns() []string {
	if len(r.row) == 2 {
		return []string{"outcome", "ack_seq"}
	}
	return escrowRows{r.fixtureRows}.Columns()
}
