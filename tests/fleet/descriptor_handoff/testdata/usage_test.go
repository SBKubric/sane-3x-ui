//go:build fleet_descriptor_handoff && fleet_publication_pg

// Usage evidence journey against the real registered schema. Every value is
// synthetic. Failures print fixed step names only: never stored values or
// database error text. All writes go through pgstore; Read only observes.
//
// One documented exception, in the disposable test database only: the
// reporter_coverage corruption step runs a single fixture-only INSERT ... SELECT
// of a synthetic usage_event (stream 1, seq 2, zero bytes) that no cursor
// acknowledges, then DELETEs exactly that row. It never touches a cursor or a
// ledger, and never runs against any production environment.
package descriptorhandoff_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// usageID returns a canonical synthetic v4 UUID from a kind and a number.
func usageID(kind, n int) string { return fmt.Sprintf("e5%06d-0000-4000-8000-%012d", kind, n) }

// usageJourney is run as a subtest of the PostgreSQL journey, on its database.
func usageJourney(t *testing.T, db *sql.DB) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	store := pgstore.New(db)

	const local = "fixture-usage-local"
	t0 := time.Unix(1_700_000_000, 123).UTC()
	t1 := t0.Add(5 * time.Second)
	asOf := t1.Add(time.Hour)
	subs := map[string]string{"main": usageID(10, 1), "other": usageID(10, 2), "base": usageID(10, 3),
		"idle": usageID(10, 4), "missing": usageID(10, 5), "finite": usageID(10, 6)}

	stream := func(n int) accounting.Issuer {
		return accounting.Issuer{Chain: usageID(1, n), Node: usageID(2, n), Assignment: usageID(3, n), Generation: 1, Incarnation: usageID(4, n)}
	}
	// apply sends one event as seq 1 of stream n, with freshly built scope.
	apply := func(n int, e accounting.Event, unlimited bool) uint64 {
		t.Helper()
		is := stream(n)
		b := pgstore.UsageBinding{Subscription: e.Subscription, Epochs: []uint64{e.Epoch}}
		if unlimited {
			b.UnlimitedEpochs = b.Epochs
		}
		e.LocalCredential, e.Seq = local, 1
		ack, err := store.ApplyUsage(ctx, pgstore.UsageScope{Issuer: is, Bindings: map[string]pgstore.UsageBinding{local: b}},
			accounting.Batch{Incarnation: is.Incarnation, FirstSeq: 1, Events: []accounting.Event{e}})
		pgMust(t, err, "apply usage")
		return ack
	}
	begin := func() *sql.Tx {
		t.Helper()
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		pgMust(t, err, "begin read transaction")
		return tx
	}
	// read uses one fresh transaction and proves Read left it open and usable.
	read := func(sub string, epoch uint64, at time.Time) (feed.Usage, error) {
		t.Helper()
		tx := begin()
		u, err := pgusage.Read(ctx, tx, sub, epoch, at)
		var one int
		pgMust(t, tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one), "caller still owns transaction")
		pgMust(t, tx.Rollback(), "rollback")
		return u, err
	}
	want := func(step string, got feed.Usage, err error, w feed.Usage) {
		t.Helper()
		if err != nil || got.UpBytes != w.UpBytes || got.DownBytes != w.DownBytes || got.Reason != w.Reason || !got.ObservedAt.Equal(w.ObservedAt) {
			t.Fatal("unexpected usage evidence: " + step)
		}
	}
	refuse := func(step string, got feed.Usage, err error) {
		t.Helper()
		if err != feed.ErrUntrustedSnapshot || got != (feed.Usage{}) {
			t.Fatal("expected the fixed refusal: " + step)
		}
	}
	ev := func(sub string, epoch, up, down uint64, at time.Time, grant string) accounting.Event {
		return accounting.Event{Subscription: sub, Epoch: epoch, Up: up, Down: down, ObservedAt: at, GrantID: grant}
	}
	rep := func(n int, minAck uint64) pgusage.Reporter {
		is := stream(n)
		return pgusage.Reporter{Chain: is.Chain, Incarnation: is.Incarnation, Node: is.Node,
			Assignment: is.Assignment, Generation: is.Generation, MinAck: minAck}
	}
	cov := func(sub string, rs ...pgusage.Reporter) pgusage.Coverage {
		return pgusage.Coverage{Subscription: sub, Epoch: 0, VerifiedAt: t1, ValidUntil: asOf.Add(time.Hour), Reporters: rs}
	}
	mainCov := func(rs ...pgusage.Reporter) pgusage.Coverage {
		c := cov(subs["main"], rs...)
		c.Epoch = 7
		return c
	}

	// A zero baseline with no usage is not observed; it is not "zero usage".
	pgMust(t, store.OpenUnlimited(ctx, subs["main"], 7, 0), "open main")
	pgMust(t, store.OpenUnlimited(ctx, subs["other"], 2, 0), "open other")
	pgMust(t, store.OpenUnlimited(ctx, subs["idle"], 0, 0), "open idle")
	pgMust(t, store.OpenUnlimited(ctx, subs["base"], 3, 100), "open baseline")
	u, err := read(subs["main"], 7, asOf)
	want("no usage", u, err, feed.Usage{Reason: "NOT_OBSERVED"})
	u, err = read(subs["idle"], 0, asOf)
	want("no usage, epoch zero", u, err, feed.Usage{Reason: "NOT_OBSERVED"})

	// One stream, exact replay, then a second distinct stream with asymmetric totals.
	first := ev(subs["main"], 7, 10, 3, t0, "")
	if apply(1, first, true) != 1 || apply(1, first, true) != 1 {
		t.Fatal("unexpected acknowledgement")
	}
	u, err = read(subs["main"], 7, asOf)
	want("first stream and replay", u, err, feed.Usage{UpBytes: "10", DownBytes: "3", ObservedAt: t0})

	// A snapshot opened before the second write keeps its answer; a new one sees it.
	held := begin()
	u, err = pgusage.Read(ctx, held, subs["main"], 7, asOf)
	want("held snapshot before write", u, err, feed.Usage{UpBytes: "10", DownBytes: "3", ObservedAt: t0})
	if apply(2, ev(subs["main"], 7, 4, 20, t1, ""), true) != 1 {
		t.Fatal("unexpected acknowledgement for second stream")
	}
	u, err = pgusage.Read(ctx, held, subs["main"], 7, asOf)
	want("held snapshot after write", u, err, feed.Usage{UpBytes: "10", DownBytes: "3", ObservedAt: t0})
	// The same old snapshot never saw the second reporter: coverage still refuses.
	u, err = pgusage.ReadCovered(ctx, held, mainCov(rep(1, 1), rep(2, 1)), asOf)
	refuse("held snapshot, second reporter missing", u, err)
	var heldOne int
	pgMust(t, held.QueryRowContext(ctx, `SELECT 1`).Scan(&heldOne), "caller still owns held transaction")
	pgMust(t, held.Rollback(), "rollback held")
	u, err = read(subs["main"], 7, asOf)
	want("new snapshot", u, err, feed.Usage{UpBytes: "14", DownBytes: "23", ObservedAt: t1})

	// Another subscription is isolated in both directions.
	apply(3, ev(subs["other"], 2, 1000, 0, t0, ""), true)
	u, err = read(subs["other"], 2, asOf)
	want("other subscription", u, err, feed.Usage{UpBytes: "1000", DownBytes: "0", ObservedAt: t0})
	u, err = read(subs["main"], 7, asOf)
	want("main unchanged by other", u, err, feed.Usage{UpBytes: "14", DownBytes: "23", ObservedAt: t1})

	// Unknown subscription, wrong epoch and an evidence time before the newest event.
	u, err = read(subs["missing"], 7, asOf)
	refuse("missing bucket", u, err)
	u, err = read(subs["main"], 8, asOf)
	refuse("wrong epoch", u, err)
	u, err = read(subs["main"], 7, t0)
	refuse("asOf before newest event", u, err)

	// Baseline spend that no event explains is a gap, never a fabricated split.
	apply(4, ev(subs["base"], 3, 5, 6, t0, ""), true)
	u, err = read(subs["base"], 3, asOf)
	want("baseline gap", u, err, feed.Usage{Reason: "USAGE_GAP"})

	// One finite granted event: only consumed bytes count, not the reservation.
	pgMust(t, store.Open(ctx, subs["finite"], 1, accounting.Quota{Bytes: 1000}, 0), "open finite")
	is := stream(5)
	claim, err := store.Claim(ctx, pgstore.ClaimScope{Issuer: is,
		Policy: accounting.Policy{Subscription: subs["finite"], Epoch: 1, Quota: accounting.Quota{Bytes: 1000}, AllowClaims: true}},
		accounting.ClaimRequest{Subscription: subs["finite"], Epoch: 1, Key: usageID(5, 1), Desired: 100}, t0)
	pgMust(t, err, "claim")
	if claim.Pending || claim.Grant.ID == "" {
		t.Fatal("expected a granted claim")
	}
	at := claim.Grant.NotBefore
	apply(5, ev(subs["finite"], 1, 7, 9, at, claim.Grant.ID), false)
	u, err = read(subs["finite"], 1, at.Add(time.Hour))
	want("finite grant", u, err, feed.Usage{UpBytes: "7", DownBytes: "9", ObservedAt: at})

	// Coverage runs last, after every writer above, so all streams exist.
	t.Run("reporter_coverage", func(t *testing.T) {
		// covRead uses the given transaction and proves it stays open and usable.
		covRead := func(tx *sql.Tx, c pgusage.Coverage, at time.Time) (feed.Usage, error) {
			t.Helper()
			u, err := pgusage.ReadCovered(ctx, tx, c, at)
			var one int
			pgMust(t, tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one), "caller still owns coverage transaction")
			return u, err
		}
		fresh := func(c pgusage.Coverage, at time.Time) (feed.Usage, error) {
			t.Helper()
			tx := begin()
			u, err := covRead(tx, c, at)
			pgMust(t, tx.Rollback(), "rollback coverage")
			return u, err
		}
		// Caller transaction settings are checked: a good roster is refused without them.
		for _, o := range []struct {
			step string
			opts sql.TxOptions
		}{
			{"read committed read only", sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true}},
			{"repeatable read writable", sql.TxOptions{Isolation: sql.LevelRepeatableRead}},
		} {
			opts := o.opts
			tx, err := db.BeginTx(ctx, &opts)
			pgMust(t, err, "begin "+o.step)
			u, err := covRead(tx, mainCov(rep(1, 1), rep(2, 1)), asOf)
			refuse(o.step, u, err)
			pgMust(t, tx.Rollback(), "rollback "+o.step)
		}

		u, err := fresh(mainCov(rep(1, 1), rep(2, 1)), asOf)
		want("covered fresh snapshot", u, err, feed.Usage{UpBytes: "14", DownBytes: "23", ObservedAt: t1})

		bad := rep(1, 1)
		bad.Assignment = usageID(3, 99)
		u, err = fresh(mainCov(bad, rep(2, 1)), asOf)
		refuse("old assignment", u, err)
		bad = rep(1, 1)
		bad.Node = usageID(2, 99)
		u, err = fresh(mainCov(bad, rep(2, 1)), asOf)
		refuse("old node identity", u, err)
		bad = rep(1, 1)
		bad.Incarnation = usageID(4, 99)
		u, err = fresh(mainCov(bad, rep(2, 1)), asOf)
		refuse("old incarnation", u, err)
		bad = rep(1, 1)
		bad.Generation = rep(1, 1).Generation + 1
		u, err = fresh(mainCov(bad, rep(2, 1)), asOf)
		refuse("wrong generation", u, err)

		// A former contributor is never excludable, even if it has since been
		// retired: its events are already in the bucket total, so a roster
		// that omits it cannot be trusted.
		u, err = fresh(mainCov(rep(1, 1)), asOf)
		refuse("unlisted reporter, former contributor not excludable even if retired", u, err)
		u, err = fresh(mainCov(rep(1, 1), rep(2, 1), rep(9, 1)), asOf)
		refuse("missing reporter", u, err)
		u, err = fresh(mainCov(rep(1, 1), rep(2, 2)), asOf)
		refuse("ahead minimum acknowledgement", u, err)

		// Extra cursors and events of other buckets never block.
		oc := cov(subs["other"], rep(3, 1))
		oc.Epoch = 2
		u, err = fresh(oc, asOf)
		want("unrelated other subscription", u, err, feed.Usage{UpBytes: "1000", DownBytes: "0", ObservedAt: t0})
		u, err = fresh(mainCov(rep(1, 1), rep(2, 1), rep(3, 1)), asOf)
		want("extra covered cursor", u, err, feed.Usage{UpBytes: "14", DownBytes: "23", ObservedAt: t1})

		// Gap and no-event classifications are preserved; coverage is per stream, not per bucket event.
		c := cov(subs["base"], rep(4, 1))
		c.Epoch = 3
		u, err = fresh(c, asOf)
		want("covered gap", u, err, feed.Usage{Reason: "USAGE_GAP"})
		u, err = fresh(cov(subs["idle"], rep(1, 1)), asOf)
		want("covered no events", u, err, feed.Usage{Reason: "NOT_OBSERVED"})

		// Validity window is half open.
		u, err = fresh(mainCov(rep(1, 1), rep(2, 1)), asOf.Add(time.Hour))
		refuse("expired coverage", u, err)

		// Corruption: an event beyond stream 1's acknowledged cursor. Both
		// cursor floors stay met, yet the covered read must refuse. Fixture-only
		// raw SQL in the disposable test database; constraints 0201..0203 are
		// satisfied: PK (chain, incarnation, seq=2) is new, the cursor and ledger
		// FKs exist, grant_id is NULL (0202), up/down are 0 (CHECKs), and no
		// reconciliation column (0203) belongs to usage_event.
		s1 := stream(1)
		snapshot := func(step string) (ack, spent, events int64) {
			t.Helper()
			pgMust(t, db.QueryRowContext(ctx, `SELECT ack_seq FROM fleet_accounting.usage_cursor
				WHERE chain_id = $1 AND agent_incarnation = $2`, s1.Chain, s1.Incarnation).Scan(&ack), "cursor "+step)
			pgMust(t, db.QueryRowContext(ctx, `SELECT spent FROM fleet_accounting.ledger
				WHERE subscription_id = $1 AND epoch = 7`, subs["main"]).Scan(&spent), "ledger "+step)
			pgMust(t, db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_accounting.usage_event
				WHERE chain_id = $1 AND agent_incarnation = $2`, s1.Chain, s1.Incarnation).Scan(&events), "count "+step)
			return
		}
		ack0, spent0, events0 := snapshot("before corruption")
		if ack0 != 1 || events0 != 1 {
			t.Fatal("unexpected stream 1 state before corruption")
		}
		res, err := db.ExecContext(ctx, `INSERT INTO fleet_accounting.usage_event
			(chain_id, agent_incarnation, seq, subscription_id, local_id, epoch, grant_id, up_bytes, down_bytes, observed_at_ns)
			SELECT chain_id, agent_incarnation, 2, subscription_id, local_id, epoch, grant_id, 0, 0, observed_at_ns
			FROM fleet_accounting.usage_event WHERE chain_id = $1 AND agent_incarnation = $2 AND seq = 1`,
			s1.Chain, s1.Incarnation)
		pgMust(t, err, "insert synthetic event")
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected exactly one inserted row")
		}
		ack1, spent1, events1 := snapshot("after corruption")
		if ack1 != ack0 || spent1 != spent0 || events1 != 2 {
			t.Fatal("unexpected cursor, ledger or event count after corruption")
		}
		u, err = read(subs["main"], 7, asOf)
		want("raw read retains totals after corruption", u, err, feed.Usage{UpBytes: "14", DownBytes: "23", ObservedAt: t1})
		u, err = fresh(mainCov(rep(1, 1), rep(2, 1)), asOf)
		refuse("covered read with event beyond cursor", u, err)

		res, err = db.ExecContext(ctx, `DELETE FROM fleet_accounting.usage_event
			WHERE chain_id = $1 AND agent_incarnation = $2 AND seq = 2`, s1.Chain, s1.Incarnation)
		pgMust(t, err, "delete synthetic event")
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected exactly one deleted row")
		}
		ack2, spent2, events2 := snapshot("after cleanup")
		if ack2 != ack0 || spent2 != spent0 || events2 != 1 {
			t.Fatal("unexpected state after cleanup")
		}
		u, err = fresh(mainCov(rep(1, 1), rep(2, 1)), asOf)
		want("covered fresh snapshot after cleanup", u, err, feed.Usage{UpBytes: "14", DownBytes: "23", ObservedAt: t1})
	})
}
