//go:build fleet_descriptor_handoff && fleet_publication_pg

// Usage evidence journey against the real registered schema. Every value is
// synthetic. Failures print fixed step names only: never stored values or
// database error text. All writes go through pgstore; Read only observes.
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
	apply(2, ev(subs["main"], 7, 4, 20, t1, ""), true)
	u, err = pgusage.Read(ctx, held, subs["main"], 7, asOf)
	want("held snapshot after write", u, err, feed.Usage{UpBytes: "10", DownBytes: "3", ObservedAt: t0})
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
}
