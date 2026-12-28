package migrations

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
)

func TestPostgres17UnlimitedUsage(t *testing.T) {
	if os.Getenv("FLEET_TEST_POSTGRES") != "1" {
		t.Skip("set FLEET_TEST_POSTGRES=1 for the disposable PostgreSQL 17 fixture")
	}
	pg := startPostgres17(t)
	script, err := RegisteredBootstrapSQL()
	if err != nil {
		t.Fatal(err)
	}
	open := func(t *testing.T, db string) (*sql.DB, *pgstore.Store) {
		t.Helper()
		pool := sql.OpenDB(usageFixtureConnector{fixtureConnector{pg, db}})
		t.Cleanup(func() { _ = pool.Close() })
		return pool, pgstore.New(pool)
	}
	writers := func(t *testing.T, db string) ([2]*pgstore.Store, func()) {
		t.Helper()
		poolA, a := open(t, db)
		poolB, b := open(t, db)
		return [2]*pgstore.Store{a, b}, func() {
			t.Helper()
			for _, pool := range []*sql.DB{poolA, poolB} {
				if err := pool.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	const epoch uint64 = 8
	sub := escrowID(900)
	t.Run("finite_zero_and_unlimited_open_contend", func(t *testing.T) {
		db := pg.createDB(t, "fleet_unlimited_open")
		pg.must(t, db, script)
		stores, closeWriters := writers(t, db)
		seed := func(s *pgstore.Store, i int) error {
			if i == 0 {
				return s.Open(t.Context(), sub, epoch, accounting.Quota{Bytes: 0}, 0)
			}
			return s.OpenUnlimited(t.Context(), sub, epoch, 7)
		}
		var errs [2]error
		competeOnEscrowTable(t, pg, db, "ledger", "SHARE", "ShareLock", "RowExclusiveLock", func(i int) {
			errs[i] = seed(stores[i], i)
		})
		var want string
		switch errs {
		case [2]error{nil, accounting.ErrConflict}:
			want = "0|0|0|0|0|0|0|0"
		case [2]error{accounting.ErrConflict, nil}:
			want = "|7|0|0|0|0|0|0"
		default:
			t.Fatalf("finite and unlimited opens = %v; want one success and one conflict", errs)
		}
		closeWriters()
		readback := func() {
			t.Helper()
			if got := pg.must(t, db, `SELECT count(*), min(epoch) FROM fleet_accounting.ledger;`); got != "1|8" {
				t.Fatalf("bucket count and epoch after reconnect = %q; want 1|8", got)
			}
			assertEscrow(t, pg, db, sub, want)
		}
		readback()
		_, fresh := open(t, db)
		// With no usage between attempts, the winner remains replayable and
		// the other mode must still be rejected from a fresh connection.
		for i, wantErr := range errs {
			if err := seed(fresh, i); err != wantErr {
				t.Fatalf("mode %d after reconnect = %v; want %v", i, err, wantErr)
			}
		}
		readback()
	})

	subscriptions := [2]string{sub, escrowID(901)}
	type report struct {
		scope pgstore.UsageScope
		batch accounting.Batch
	}
	newReport := func(i int, order [2]int, amounts [2][2]uint64) report {
		issuer := accounting.Issuer{Chain: escrowID(910 + i), Node: escrowID(920 + i), Assignment: escrowID(930 + i), Incarnation: escrowID(940 + i), Generation: 9}
		locals := [2]string{"local-a", "local-b"}
		scope := pgstore.UsageScope{Issuer: issuer, Bindings: make(map[string]pgstore.UsageBinding, len(locals))}
		for j, id := range subscriptions {
			scope.Bindings[locals[j]] = pgstore.UsageBinding{Subscription: id, Epochs: []uint64{epoch}, UnlimitedEpochs: []uint64{epoch}}
		}
		batch := accounting.Batch{Incarnation: issuer.Incarnation, FirstSeq: 1}
		for j, target := range order {
			batch.Events = append(batch.Events, accounting.Event{
				Seq: uint64(j + 1), Subscription: subscriptions[target], LocalCredential: locals[target], Epoch: epoch,
				Up: amounts[j][0], Down: amounts[j][1], ObservedAt: time.Unix(100, int64(j)).UTC(),
			})
		}
		return report{scope, batch}
	}
	first := newReport(0, [2]int{0, 1}, [2][2]uint64{{3, 2}, {0, 1}})
	second := newReport(1, [2]int{1, 0}, [2][2]uint64{{4, 6}, {1, 2}})
	firstRows := fmt.Sprintf("%s|%s|2|2|0|3|3|{1,2}|%s,%s", first.scope.Issuer.Chain, first.scope.Issuer.Incarnation, subscriptions[0], subscriptions[1])
	secondRows := fmt.Sprintf("%s|%s|2|2|0|5|8|{1,2}|%s,%s", second.scope.Issuer.Chain, second.scope.Issuer.Incarnation, subscriptions[1], subscriptions[0])
	for _, tc := range []struct {
		name, db, journal string
		spent             [2]int
		other             report
	}{
		{"simultaneous_duplicate_batch", "fleet_unlimited_duplicate", firstRows, [2]int{12, 12}, first},
		{"two_streams_report_shared_pair_in_reverse_order", "fleet_unlimited_streams", firstRows + "\n" + secondRows, [2]int{15, 22}, second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := pg.createDB(t, tc.db)
			pg.must(t, db, script)
			stores, closeWriters := writers(t, db)
			for i, baseline := range [2]uint64{7, 11} {
				if err := stores[0].OpenUnlimited(t.Context(), subscriptions[i], epoch, baseline); err != nil {
					t.Fatalf("open unlimited bucket %d: %v", i, err)
				}
			}
			reports := [2]report{first, tc.other}
			var acks [2]uint64
			var errs [2]error
			write := func(i int) {
				r := reports[i]
				acks[i], errs[i] = stores[i].ApplyUsage(t.Context(), r.scope, r.batch)
			}
			if first.scope.Issuer == tc.other.scope.Issuer {
				// Release both duplicate calls at the cursor insert. A ledger
				// barrier is too late here: one already holds the stream lock.
				competeOnEscrowTable(t, pg, db, "usage_cursor", "SHARE", "ShareLock", "RowExclusiveLock", write)
			} else {
				// Separate cursors let both writers reach the shared ledger. Batch
				// order is opposite, but the routines must lock in UUID order.
				competeForEscrow(t, pg, db, write)
			}
			if acks != [2]uint64{2, 2} || errs != [2]error{} {
				t.Fatalf("concurrent usage = ACKs %v, errors %v; want [2 2] with no errors", acks, errs)
			}
			closeWriters()

			readback := func() {
				t.Helper()
				for i, spent := range tc.spent {
					assertEscrow(t, pg, db, subscriptions[i], fmt.Sprintf("|%d|0|0|0|0|0|0", spent))
				}
				const state = `SELECT c.chain_id, c.agent_incarnation, c.ack_seq, count(e.seq), count(e.grant_id),
    sum(e.up_bytes), sum(e.down_bytes), array_agg(e.seq ORDER BY e.seq),
    string_agg(e.subscription_id::text, ',' ORDER BY e.seq)
FROM fleet_accounting.usage_cursor c LEFT JOIN fleet_accounting.usage_event e USING (chain_id, agent_incarnation)
GROUP BY c.chain_id, c.agent_incarnation, c.ack_seq ORDER BY c.chain_id, c.agent_incarnation;`
				if got := pg.must(t, db, state); got != tc.journal {
					t.Fatalf("durable stream ACKs and journal = %q; want %q", got, tc.journal)
				}
			}
			readback() // psql opens independent sessions after the writers close.
			_, fresh := open(t, db)
			for i, r := range reports {
				prefix := r.batch
				prefix.Events = prefix.Events[:1]
				if ack, err := fresh.ApplyUsage(t.Context(), r.scope, prefix); ack != 2 || err != nil {
					t.Fatalf("prefix replay %d after reconnect = (%d, %v); want durable ACK 2", i, ack, err)
				}
			}
			readback()
		})
	}
}
