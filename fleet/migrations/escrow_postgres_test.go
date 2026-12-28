package migrations

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
)

func TestPostgres17Escrow(t *testing.T) {
	if os.Getenv("FLEET_TEST_POSTGRES") != "1" {
		t.Skip("set FLEET_TEST_POSTGRES=1 to run against a disposable local PostgreSQL 17 container")
	}
	pg := startPostgres17(t)
	db := pg.createDB(t, "fleet_escrow")
	// Exercise the exact E07 SQL transactionally, without registering it here.
	script, err := os.ReadFile("e07/0200_create_accounting.sql")
	if err != nil {
		t.Fatal(err)
	}
	pg.must(t, db, "BEGIN;\n"+string(script)+"\nROLLBACK;")
	if got := pg.must(t, db, `SELECT to_regnamespace('fleet_accounting') IS NULL;`); got != "t" {
		t.Fatal("rolling back the E07 migration left its schema behind")
	}
	pg.must(t, db, "BEGIN;\n"+string(script)+"\nCOMMIT;")
	if got := pg.must(t, db, `SELECT array_agg(tablename ORDER BY tablename) FROM pg_catalog.pg_tables WHERE schemaname = 'fleet_accounting';`); got != "{byte_grant,ledger}" {
		t.Fatalf("unexpected E07 tables: %s", got)
	}

	newStore := func(t *testing.T) (*sql.DB, *pgstore.Store) {
		pool := sql.OpenDB(escrowConnector{fixtureConnector{pg, db}})
		t.Cleanup(func() { _ = pool.Close() })
		return pool, pgstore.New(pool)
	}
	now := time.Date(2026, 12, 24, 11, 0, 0, 123, time.UTC)
	issuer := func(i int) accounting.Issuer {
		return accounting.Issuer{Chain: escrowID(i), Node: escrowID(i + 10), Assignment: escrowID(i + 20), Incarnation: escrowID(i + 30), Generation: 9}
	}
	const epoch uint64 = 8
	authority := func(sub string, quota uint64, i int) pgstore.ClaimScope {
		return pgstore.ClaimScope{Issuer: issuer(i), Policy: accounting.Policy{
			Subscription: sub, Epoch: epoch, Quota: accounting.Quota{Bytes: quota}, AllowClaims: true,
		}}
	}
	request := func(sub string, key int, bytes uint64) accounting.ClaimRequest {
		return accounting.ClaimRequest{Subscription: sub, Epoch: epoch, Key: escrowID(key), Desired: bytes}
	}

	t.Run("two_REALs_race_for_one_finite_pool", func(t *testing.T) {
		for i, desired := range []uint64{65, 90} {
			t.Run(fmt.Sprint(desired), func(t *testing.T) {
				pool, store := newStore(t)
				sub := escrowID(100 + i)
				if err := store.Open(t.Context(), sub, epoch, accounting.Quota{Bytes: 100}, 10); err != nil {
					t.Fatal(err)
				}
				req := request(sub, 300+i, desired) // same key, different exact issuer namespaces
				var results [2]accounting.ClaimResult
				var errs [2]error
				competeForEscrow(t, pg, db, func(j int) {
					results[j], errs[j] = store.Claim(t.Context(), authority(sub, 100, j+1), req, now)
				})
				if err := pool.Close(); err != nil {
					t.Fatal(err)
				}
				_, fresh := newStore(t)
				var total uint64
				for j, r := range results {
					if errs[j] != nil || (r.Pending && r.Grant != (accounting.Receipt{})) || (!r.Pending && (r.Grant.ID == "" ||
						r.Grant.Issuer != issuer(j+1) || r.Grant.Subscription != sub || r.Grant.Epoch != epoch ||
						r.Grant.NotBefore != now || r.Grant.NotAfter != now.Add(time.Hour) || r.Grant.Revision != 1 ||
						r.Grant.ETag != `"`+r.Grant.ID+`-r1"` || r.Grant.Amount == 0 || r.Grant.Amount > desired)) {
						t.Fatalf("REAL %d result = %+v, %v", j, r, errs[j])
					}
					total += r.Grant.Amount
					if replay, err := fresh.Claim(t.Context(), authority(sub, 100, j+1), req, now.Add(2*time.Hour)); err != nil || replay != r {
						t.Fatalf("REAL %d fresh-session replay = %+v, %v; want %+v", j, replay, err, r)
					}
				}
				if total != 90 || results[0].Grant.ID == results[1].Grant.ID ||
					(desired == 90 && results[0].Pending == results[1].Pending) || (desired == 65 && (results[0].Pending || results[1].Pending)) {
					t.Fatalf("claims not disjoint: %+v", results)
				}
				grantCount := 2
				if desired == 90 {
					grantCount = 1
				}
				assertEscrow(t, pg, db, sub, fmt.Sprintf("100|10|90|0|2|%d|90|0", grantCount))
				if err := fresh.QuarantineExpired(t.Context(), sub, epoch, now.Add(time.Hour-time.Nanosecond)); err != nil {
					t.Fatal(err)
				}
				assertEscrow(t, pg, db, sub, fmt.Sprintf("100|10|90|0|2|%d|90|0", grantCount))
				for range 2 {
					if err := fresh.QuarantineExpired(t.Context(), sub, epoch, now.Add(time.Hour)); err != nil {
						t.Fatal(err)
					}
				}
				assertEscrow(t, pg, db, sub, fmt.Sprintf("100|10|0|90|2|%d|0|90", grantCount))
				for j, want := range results {
					if got, err := fresh.Claim(t.Context(), authority(sub, 100, j+1), req, now.Add(25*time.Hour)); err != nil || got != want {
						t.Fatalf("post-quarantine replay = %+v, %v; want %+v", got, err, want)
					}
				}
				if got, err := fresh.Claim(t.Context(), authority(sub, 100, 1), request(sub, 310+i, 1), now.Add(25*time.Hour)); err != nil || got != (accounting.ClaimResult{Pending: true}) {
					t.Fatalf("expiry apparently released quota: %+v, %v", got, err)
				}
				assertEscrow(t, pg, db, sub, fmt.Sprintf("100|10|0|90|3|%d|0|90", grantCount))
			})
		}
	})

	t.Run("concurrent_key_replay_and_cross_subscription_conflict", func(t *testing.T) {
		_, store := newStore(t)
		left, right := escrowID(105), escrowID(106)
		for _, id := range []string{left, right} {
			if err := store.Open(t.Context(), id, epoch, accounting.Quota{Bytes: 10}, 0); err != nil {
				t.Fatal(err)
			}
		}
		req := request(left, 315, 4)
		var results [2]accounting.ClaimResult
		var errs [2]error
		competeForEscrow(t, pg, db, func(i int) {
			results[i], errs[i] = store.Claim(t.Context(), authority(left, 10, 1), req, now)
		})
		if errs[0] != nil || errs[1] != nil || results[0] != results[1] || results[0].Grant.Amount != 4 {
			t.Fatalf("concurrent exact replay = %+v, %v", results, errs)
		}
		assertEscrow(t, pg, db, left, "10|0|4|0|1|1|4|0")
		// Distinct subscriptions lock different buckets. Force both writers past
		// the key lookup to contend at INSERT, where the global issuer key wins.
		ids := []string{left, right}
		competeOnEscrowTable(t, pg, db, "byte_grant", "SHARE", "ShareLock", "RowExclusiveLock", func(i int) {
			sub := ids[i]
			results[i], errs[i] = store.Claim(t.Context(), authority(sub, 10, 1), request(sub, 316, 3), now)
		})
		winner := 0
		if errs[0] != nil {
			winner = 1
		}
		if errs[winner] != nil || errs[1-winner] != accounting.ErrIdempotency ||
			results[winner].Grant.Amount != 3 || results[winner].Grant.Subscription != ids[winner] ||
			results[1-winner] != (accounting.ClaimResult{}) {
			t.Fatalf("cross-bucket concurrent key = %+v, %v", results, errs)
		}
		if winner == 0 {
			assertEscrow(t, pg, db, left, "10|0|7|0|2|2|7|0")
			assertEscrow(t, pg, db, right, "10|0|0|0|0|0|0|0")
		} else {
			assertEscrow(t, pg, db, left, "10|0|4|0|1|1|4|0")
			assertEscrow(t, pg, db, right, "10|0|3|0|1|1|3|0")
		}
	})

	t.Run("scope_and_epoch_fence_before_fresh_issuance_with_exact_replay", func(t *testing.T) {
		_, store := newStore(t)
		sub, other := escrowID(110), escrowID(111)
		for _, id := range []string{sub, other} {
			if err := store.Open(t.Context(), id, epoch, accounting.Quota{Bytes: 10}, 0); err != nil {
				t.Fatal(err)
			}
		}
		scope := authority(sub, 10, 1)
		req := request(sub, 320, 4)
		original, err := store.Claim(t.Context(), scope, req, now)
		if err != nil || original.Pending || original.Grant.Amount != 4 {
			t.Fatalf("initial issue = %+v, %v", original, err)
		}
		fresh := request(sub, 321, 4)
		advanced := scope
		advanced.Policy.Epoch++ // only the owner changes the live authority
		if got, err := store.Claim(t.Context(), advanced, req, now.Add(time.Hour)); err != nil || got != original {
			t.Fatalf("authorized replay before epoch CAS = %+v, %v", got, err)
		}
		freshNewEpoch := fresh
		freshNewEpoch.Epoch++
		for _, tc := range []struct {
			scope pgstore.ClaimScope
			req   accounting.ClaimRequest
			want  error
		}{
			{scope, request(other, 320, 4), accounting.ErrScope},
			{scope, request(escrowID(112), 320, 4), accounting.ErrScope},
			{authority(other, 10, 1), request(other, 320, 4), accounting.ErrIdempotency},
			{scope, request(sub, 320, 5), accounting.ErrIdempotency},
			{scope, request(sub, 320, 0), accounting.ErrInvalid},
			{scope, accounting.ClaimRequest{Subscription: sub, Epoch: epoch + 1, Key: req.Key, Desired: req.Desired}, accounting.ErrIdempotency},
			{scope, freshNewEpoch, accounting.ErrStale},
			{advanced, fresh, accounting.ErrStale},
			{advanced, freshNewEpoch, accounting.ErrStale},
		} {
			if got, err := store.Claim(t.Context(), tc.scope, tc.req, now); err != tc.want || got != (accounting.ClaimResult{}) {
				t.Fatalf("claim %v = %+v, %v; want %v", tc.req, got, err, tc.want)
			}
		}
		if err := store.Open(t.Context(), sub, epoch+1, accounting.Quota{Bytes: 10}, 0); err != accounting.ErrStale {
			t.Fatalf("opening a replacement epoch = %v", err)
		}
		assertEscrow(t, pg, db, sub, "10|0|4|0|1|1|4|0")
		assertEscrow(t, pg, db, other, "10|0|0|0|0|0|0|0")
	})

	t.Run("unrepresentable_live_inputs_do_not_hide_committed_claims", func(t *testing.T) {
		pool, store := newStore(t)
		sub, other := escrowID(115), escrowID(116)
		for _, id := range []string{sub, other} {
			if err := store.Open(t.Context(), id, epoch, accounting.Quota{Bytes: 10}, 2); err != nil {
				t.Fatal(err)
			}
		}
		issuedReq, pendingReq := request(sub, 325, 8), request(sub, 326, 1)
		scope := authority(sub, 10, 1)
		issued, err := store.Claim(t.Context(), scope, issuedReq, now)
		if err != nil || issued.Pending || issued.Grant.Amount != 8 {
			t.Fatalf("initial grant = %+v, %v", issued, err)
		}
		pending, err := store.Claim(t.Context(), scope, pendingReq, now)
		if err != nil || pending != (accounting.ClaimResult{Pending: true}) {
			t.Fatalf("initial pending = %+v, %v", pending, err)
		}
		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
		_, fresh := newStore(t)
		afterRange := time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC)
		beforeRange := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
		const tooLarge = uint64(math.MaxInt64) + 1
		for _, tc := range []struct {
			name   string
			change func(*accounting.Policy, *time.Time)
			miss   error
		}{
			{"expiry_2300", func(p *accounting.Policy, _ *time.Time) { p.ExpiresAt = &afterRange }, accounting.ErrOverflow},
			{"explicit_expiry_0001", func(p *accounting.Policy, _ *time.Time) { p.ExpiresAt = &beforeRange }, accounting.ErrOverflow},
			{"live_epoch", func(p *accounting.Policy, _ *time.Time) { p.Epoch = tooLarge }, accounting.ErrOverflow},
			{"live_quota", func(p *accounting.Policy, _ *time.Time) { p.Quota.Bytes = tooLarge }, accounting.ErrOverflow},
			{"inconsistent_live_quota", func(p *accounting.Policy, _ *time.Time) { p.Quota.Unlimited = true }, accounting.ErrInvalid},
			{"trusted_time_2300", func(_ *accounting.Policy, at *time.Time) { *at = afterRange }, accounting.ErrOverflow},
			{"trusted_time_before_unix_epoch", func(_ *accounting.Policy, at *time.Time) { *at = time.Unix(0, -1) }, accounting.ErrOverflow},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cs, at := scope, now.Add(2*time.Hour)
				tc.change(&cs.Policy, &at)
				for _, r := range []struct {
					req  accounting.ClaimRequest
					want accounting.ClaimResult
				}{{issuedReq, issued}, {pendingReq, pending}} {
					if got, err := fresh.Claim(t.Context(), cs, r.req, at); err != nil || got != r.want {
						t.Errorf("exact replay = %+v, %v; want %+v", got, err, r.want)
					}
					changed := r.req
					changed.Desired++
					if got, err := fresh.Claim(t.Context(), cs, changed, at); err != accounting.ErrIdempotency || got != (accounting.ClaimResult{}) {
						t.Errorf("changed request = %+v, %v; want idempotency conflict", got, err)
					}
				}
				changedEpoch := issuedReq
				changedEpoch.Epoch++
				if got, err := fresh.Claim(t.Context(), cs, changedEpoch, at); err != accounting.ErrIdempotency || got != (accounting.ClaimResult{}) {
					t.Errorf("changed request epoch = %+v, %v; want idempotency conflict", got, err)
				}
				for _, target := range []string{other, escrowID(117)} {
					if got, err := fresh.Claim(t.Context(), cs, request(target, 325, 8), at); err != accounting.ErrScope || got != (accounting.ClaimResult{}) {
						t.Errorf("unbound target = %+v, %v; want scope denial", got, err)
					}
				}
				otherScope := cs
				otherScope.Policy.Subscription = other
				if got, err := fresh.Claim(t.Context(), otherScope, request(other, 325, 8), at); err != accounting.ErrIdempotency || got != (accounting.ClaimResult{}) {
					t.Errorf("changed authorized target = %+v, %v; want idempotency conflict", got, err)
				}
				if got, err := fresh.Claim(t.Context(), otherScope, request(other, 327, 1), at); err != tc.miss || got != (accounting.ClaimResult{}) {
					t.Errorf("fresh key with free capacity = %+v, %v; want %v", got, err, tc.miss)
				}
				otherIssuer := cs
				otherIssuer.Issuer = issuer(2)
				if got, err := fresh.Claim(t.Context(), otherIssuer, issuedReq, at); err != tc.miss || got != (accounting.ClaimResult{}) {
					t.Errorf("same key from a different authorized issuer = %+v, %v; want %v", got, err, tc.miss)
				}
				for _, bad := range []struct {
					scope pgstore.ClaimScope
					req   accounting.ClaimRequest
					want  error
				}{
					{cs, request(sub, 325, 0), accounting.ErrInvalid},
					{cs, request(sub, 325, tooLarge), accounting.ErrOverflow},
					{cs, accounting.ClaimRequest{Subscription: sub, Epoch: epoch, Key: "INVALID", Desired: 8}, accounting.ErrInvalid},
					{cs, accounting.ClaimRequest{Subscription: sub, Epoch: tooLarge, Key: issuedReq.Key, Desired: 8}, accounting.ErrOverflow},
				} {
					if got, err := fresh.Claim(t.Context(), bad.scope, bad.req, at); err != bad.want || got != (accounting.ClaimResult{}) {
						t.Errorf("invalid request = %+v, %v; want %v", got, err, bad.want)
					}
				}
				badIssuer := cs
				badIssuer.Issuer.Generation = tooLarge
				if got, err := fresh.Claim(t.Context(), badIssuer, issuedReq, at); err != accounting.ErrOverflow || got != (accounting.ClaimResult{}) {
					t.Errorf("issuer generation overflow = %+v, %v", got, err)
				}
			})
		}
		assertEscrow(t, pg, db, sub, "10|2|8|0|2|1|8|0")
		assertEscrow(t, pg, db, other, "10|2|0|0|0|0|0|0")
	})

	t.Run("missing_reservation_write_rolls_back_receipt_and_key", func(t *testing.T) {
		_, store := newStore(t)
		sub := escrowID(120)
		if err := store.Open(t.Context(), sub, epoch, accounting.Quota{Bytes: 10}, 1); err != nil {
			t.Fatal(err)
		}
		pg.must(t, db, `CREATE FUNCTION fleet_accounting.fixture_reservation_failure() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.reserved = 5 THEN RAISE EXCEPTION 'fixture-reservation-not-for-output'; END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER fixture_reservation_failure BEFORE UPDATE OF reserved ON fleet_accounting.ledger
    FOR EACH ROW EXECUTE FUNCTION fleet_accounting.fixture_reservation_failure();`)
		for _, qty := range []uint64{5, 6} {
			if got, err := store.Claim(t.Context(), authority(sub, 10, 1), request(sub, 330, qty), now); err != accounting.ErrUnavailable || got != (accounting.ClaimResult{}) {
				t.Fatalf("claim with failed or skipped counter update = %+v, %v", got, err)
			}
			assertEscrow(t, pg, db, sub, "10|1|0|0|0|0|0|0")
		}
		pg.must(t, db, `DROP TRIGGER fixture_reservation_failure ON fleet_accounting.ledger;`)
		_, fresh := newStore(t)
		if got, err := fresh.Claim(t.Context(), authority(sub, 10, 1), request(sub, 330, 7), now); err != nil || got.Grant.Amount != 7 {
			t.Fatalf("retry after rollback = %+v, %v", got, err)
		}
		assertEscrow(t, pg, db, sub, "10|1|7|0|1|1|7|0")
	})

	t.Run("skipped_quarantine_counter_rolls_back_and_retry_moves_once", func(t *testing.T) {
		pool, store := newStore(t)
		sub := escrowID(125)
		if err := store.Open(t.Context(), sub, epoch, accounting.Quota{Bytes: 10}, 2); err != nil {
			t.Fatal(err)
		}
		for i, amount := range []uint64{4, 3} {
			if got, err := store.Claim(t.Context(), authority(sub, 10, i+1), request(sub, 335+i, amount), now.Add(time.Duration(i)*time.Minute)); err != nil || got.Grant.Amount != amount {
				t.Fatalf("fixture grant %d = %+v, %v", i, got, err)
			}
		}
		const before = "10|2|7|0|2|2|7|0"
		assertEscrow(t, pg, db, sub, before)
		pg.must(t, db, `CREATE FUNCTION fleet_accounting.fixture_skip_quarantine_counter() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RETURN NULL; END $$;
CREATE TRIGGER fixture_skip_quarantine_counter BEFORE UPDATE OF quarantined ON fleet_accounting.ledger
    FOR EACH ROW EXECUTE FUNCTION fleet_accounting.fixture_skip_quarantine_counter();`)
		cut := now.Add(time.Hour)
		pg.wantError(t, db, fmt.Sprintf(`SELECT fleet_accounting.quarantine_expired('%s', %d, %d);`, sub, epoch, cut.UnixNano()), "quarantine write missing")
		if err := store.QuarantineExpired(t.Context(), sub, epoch, cut); err != accounting.ErrUnavailable {
			t.Fatalf("silently skipped quarantine counter update = %v", err)
		}
		assertEscrow(t, pg, db, sub, before)
		pg.must(t, db, `DROP TRIGGER fixture_skip_quarantine_counter ON fleet_accounting.ledger;`)
		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
		_, fresh := newStore(t)
		for range 2 {
			if err := fresh.QuarantineExpired(t.Context(), sub, epoch, cut); err != nil {
				t.Fatal(err)
			}
			assertEscrow(t, pg, db, sub, "10|2|3|4|2|2|3|4")
		}
	})

	t.Run("finite_limits_and_exact_expiry", func(t *testing.T) {
		_, store := newStore(t)
		sub, capped, exhausted := escrowID(130), escrowID(131), escrowID(132)
		const max = uint64(math.MaxInt64)
		for _, bad := range []struct{ epoch, quota, spent uint64 }{{max + 1, 0, 0}, {epoch, max + 1, 0}, {epoch, max, max + 1}} {
			if err := store.Open(t.Context(), sub, bad.epoch, accounting.Quota{Bytes: bad.quota}, bad.spent); err != accounting.ErrOverflow {
				t.Fatalf("out-of-range open = %v", err)
			}
		}
		if err := store.Open(t.Context(), sub, epoch, accounting.Quota{Unlimited: true}, 0); err != accounting.ErrConflict {
			t.Fatalf("unlimited open = %v", err)
		}
		for _, x := range []struct {
			id           string
			quota, spent uint64
		}{{sub, max, max - 2}, {capped, max, 0}, {exhausted, 0, 0}} {
			if err := store.Open(t.Context(), x.id, epoch, accounting.Quota{Bytes: x.quota}, x.spent); err != nil {
				t.Fatal(err)
			}
		}
		scope := authority(sub, max, 1)
		req := request(sub, 340, max)
		if err := store.Open(t.Context(), sub, epoch, accounting.Quota{Bytes: max}, max-2); err != nil {
			t.Fatalf("exact open replay = %v", err)
		}
		if err := store.Open(t.Context(), sub, epoch, accounting.Quota{Bytes: max}, max-1); err != accounting.ErrConflict {
			t.Fatalf("open with changed baseline = %v", err)
		}
		for _, mutate := range []func(*pgstore.ClaimScope, *accounting.ClaimRequest){
			func(_ *pgstore.ClaimScope, r *accounting.ClaimRequest) { r.Desired = max + 1 },
			func(_ *pgstore.ClaimScope, r *accounting.ClaimRequest) { r.Epoch = max + 1 },
			func(s *pgstore.ClaimScope, _ *accounting.ClaimRequest) { s.Issuer.Generation = max + 1 },
			func(s *pgstore.ClaimScope, _ *accounting.ClaimRequest) { s.Policy.Epoch = max + 1 },
			func(s *pgstore.ClaimScope, _ *accounting.ClaimRequest) { s.Policy.Quota.Bytes = max + 1 },
		} {
			cs, r := scope, req
			mutate(&cs, &r)
			if got, err := store.Claim(t.Context(), cs, r, now); err != accounting.ErrOverflow || got != (accounting.ClaimResult{}) {
				t.Fatalf("out-of-range claim = %+v, %v", got, err)
			}
		}
		for _, at := range []time.Time{time.Unix(0, -1), time.Unix(0, math.MaxInt64), time.Unix(0, math.MaxInt64).Add(time.Nanosecond)} {
			if got, err := store.Claim(t.Context(), scope, req, at); err != accounting.ErrOverflow || got != (accounting.ClaimResult{}) {
				t.Fatalf("nonrepresentable grant window = %+v, %v", got, err)
			}
		}
		for _, denied := range []accounting.Policy{
			{Subscription: sub, Epoch: epoch, Quota: scope.Policy.Quota, AllowClaims: false},
			{Subscription: sub, Epoch: epoch, Quota: accounting.Quota{Bytes: max - 1}, AllowClaims: true},
			{Subscription: sub, Epoch: epoch, Quota: accounting.Quota{Unlimited: true}, AllowClaims: true},
			{Subscription: sub, Epoch: epoch, Quota: scope.Policy.Quota, AllowClaims: true, ExpiresAt: &now},
		} {
			if got, err := store.Claim(t.Context(), pgstore.ClaimScope{Issuer: scope.Issuer, Policy: denied}, req, now); err != accounting.ErrConflict || got != (accounting.ClaimResult{}) {
				t.Fatalf("disabled, expired or changed finite policy issued = %+v, %v", got, err)
			}
		}
		if got, err := store.Claim(t.Context(), authority(exhausted, 0, 1), request(exhausted, 342, 1), now); err != accounting.ErrConflict || got != (accounting.ClaimResult{}) {
			t.Fatalf("finite zero issued = %+v, %v", got, err)
		}
		assertEscrow(t, pg, db, sub, fmt.Sprintf("%d|%d|0|0|0|0|0|0", max, max-2))
		if got, err := store.Claim(t.Context(), scope, req, now); err != nil || got.Grant.Amount != 2 {
			t.Fatalf("last safe capacity = %+v, %v", got, err)
		}
		pg.wantError(t, db, fmt.Sprintf(`UPDATE fleet_accounting.ledger SET reserved = 3 WHERE subscription_id = '%s';`, sub), "violates check constraint")
		assertEscrow(t, pg, db, sub, fmt.Sprintf("%d|%d|2|0|1|1|2|0", max, max-2))
		capScope := authority(capped, max, 1)
		expires := now.Add(time.Nanosecond)
		capScope.Policy.ExpiresAt = &expires
		if got, err := store.Claim(t.Context(), capScope, request(capped, 341, max), now); err != nil || got.Grant.Amount != 256<<20 || got.Grant.NotAfter != expires {
			t.Fatalf("lab cap or exact expiry = %+v, %v", got, err)
		}
	})
}

func escrowID(n int) string { return fmt.Sprintf("e7000000-0000-4000-8000-%012d", n) }

func assertEscrow(t *testing.T, pg postgresTest, db, sub, want string) {
	t.Helper()
	got := pg.must(t, db, fmt.Sprintf(`SELECT l.quota, l.spent, l.reserved, l.quarantined, count(g.idempotency_key), count(g.id),
COALESCE(sum(g.amount) FILTER (WHERE NOT g.quarantined), 0), COALESCE(sum(g.amount) FILTER (WHERE g.quarantined), 0)
FROM fleet_accounting.ledger l LEFT JOIN fleet_accounting.byte_grant g USING (subscription_id, epoch)
WHERE l.subscription_id = '%s' GROUP BY l.subscription_id;`, sub))
	if got != want {
		t.Fatalf("quota|spent|reserved|quarantined|claims|grants|active grant bytes|quarantined grant bytes = %s; want %s", got, want)
	}
}

func competeForEscrow(t *testing.T, pg postgresTest, db string, write func(int)) {
	t.Helper()
	competeOnEscrowTable(t, pg, db, "ledger", "EXCLUSIVE", "ExclusiveLock", "RowShareLock", write)
}

func competeOnEscrowTable(t *testing.T, pg postgresTest, db, table, lock, held, waiting string, write func(int)) {
	t.Helper()
	// Identifiers and modes are fixed fixture values supplied in the test.
	release := pg.holdTransaction(t, db, "LOCK TABLE fleet_accounting."+table+" IN "+lock+" MODE;")
	const relation = `SELECT count(*) FROM pg_locks WHERE locktype = 'relation' AND relation = 'fleet_accounting.%s'::regclass
AND database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND mode = '%s' AND `
	awaitPostgres(t, 3*time.Second, func() bool {
		return pg.must(t, db, fmt.Sprintf(relation+`granted;`, table, held)) == "1"
	}, "fixture's escrow table lock")
	var workers sync.WaitGroup
	defer func() {
		release()
		workers.Wait()
	}()
	for i := range 2 {
		workers.Go(func() { write(i) })
	}
	awaitPostgres(t, 4*time.Second, func() bool {
		return pg.must(t, db, fmt.Sprintf(relation+`NOT granted;`, table, waiting)) == "2"
	}, "two concurrent REAL claims waiting for "+table)
}

// Reuse the pinned harness's Unix-socket \bind transport; only the names and
// width of the result projection differ from the E02 operations fixtures.
type escrowConnector struct{ fixtureConnector }
type escrowConn struct{ fixtureConn }
type escrowRows struct{ *fixtureRows }

func (c escrowConnector) Connect(context.Context) (driver.Conn, error) {
	return escrowConn{fixtureConn{c.fixtureConnector}}, nil
}

func (c escrowConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	r, err := c.fixtureConn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return escrowRows{r.(*fixtureRows)}, nil
}

func (r escrowRows) Columns() []string {
	if len(r.row) == 1 {
		return []string{"outcome"}
	}
	return []string{"outcome", "grant_id", "granted", "start_ns", "end_ns"}
}
