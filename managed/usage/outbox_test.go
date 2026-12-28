package usage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func pendingIs(t *testing.T, s *Store, i Issuer, limit int, want ...uint64) Batch {
	t.Helper()
	b, err := s.Pending(t.Context(), i, limit)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Events) != len(want) {
		t.Fatalf("pending count = %d; want %d", len(b.Events), len(want))
	}
	if len(want) > 0 && (b.Incarnation != i.Incarnation || b.FirstSeq != want[0]) {
		t.Fatalf("wrong batch header: %#v", b)
	}
	for j, n := range want {
		if b.Events[j].Seq != n {
			t.Fatalf("event %d has sequence %d; want %d", j, b.Events[j].Seq, n)
		}
	}
	return b
}

func TestUnackedSuffixAndSentCeilingSurviveReopen(t *testing.T) {
	db, s, path := bindTest(t)
	ctx := t.Context()
	for n := range 3 {
		d, b := fixture(fmt.Sprint(n))
		appendIs(t, ctx, s, reader, d, b, uint64(n+1))
	}
	first := pendingIs(t, s, issuer, 2, 1, 2)
	ack := func(seq string) Ack { return Ack{Incarnation: issuer.Incarnation, Seq: seq} }
	errIs(t, s.Acknowledge(ctx, issuer, ack("1")), ErrConflict) // Selecting is not sending.
	bad := first
	bad.Events = append([]Event(nil), first.Events...)
	bad.Events[0].Up++
	errIs(t, s.MarkSent(ctx, issuer, bad), ErrConflict)
	bad.Events = bad.Events[1:]
	bad.FirstSeq = 2
	errIs(t, s.MarkSent(ctx, issuer, bad), ErrConflict) // Cannot mark a gap.
	if err := s.MarkSent(ctx, issuer, first); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, s = openTest(t, path)
	if retry := pendingIs(t, s, issuer, 2, 1, 2); !reflect.DeepEqual(retry, first) {
		t.Fatalf("retry payload changed: %#v vs %#v", retry, first)
	}
	errIs(t, s.Acknowledge(ctx, issuer, ack("3")), ErrConflict)
	for _, v := range []string{"", "-1", "+1", "01", " 1", "1.0", "1e0", "18446744073709551616"} {
		t.Run("malformed-"+v, func(t *testing.T) { errIs(t, s.Acknowledge(t.Context(), issuer, ack(v)), ErrInvalid) })
	}
	errIs(t, s.Acknowledge(ctx, issuer, Ack{Incarnation: incB, Seq: "1"}), ErrStale)
	foreign := issuer
	foreign.Node = nodeB
	errIs(t, s.Acknowledge(ctx, foreign, ack("1")), ErrScope)
	stale := issuer
	stale.Generation++
	errIs(t, s.Acknowledge(ctx, stale, ack("1")), ErrStale)
	pendingIs(t, s, issuer, 4, 1, 2, 3)
	if err := s.Acknowledge(ctx, issuer, ack("1")); err != nil {
		t.Fatal(err)
	}
	pendingIs(t, s, issuer, 4, 2, 3)
	errIs(t, s.Acknowledge(ctx, issuer, ack("0")), ErrStale)
	if err := s.Acknowledge(ctx, issuer, ack("1")); err != nil {
		t.Fatal(err)
	}
	if err := s.Acknowledge(ctx, issuer, ack("2")); err != nil {
		t.Fatal(err)
	}
	pendingIs(t, s, issuer, 4, 3)
	d, b := fixture("0")
	appendIs(t, ctx, s, reader, d, b, 1) // ACK did not erase the source receipt.
	d.Down++
	_, err := s.Append(ctx, reader, d, b)
	errIs(t, err, ErrConflict)
	last := pendingIs(t, s, issuer, 4, 3)
	if err := s.MarkSent(ctx, issuer, last); err != nil {
		t.Fatal(err)
	}
	if err := s.Acknowledge(ctx, issuer, ack("3")); err != nil {
		t.Fatal(err)
	}
	pendingIs(t, s, issuer, 4)
}

func TestFenceAndReplacementDoNotTransferCursorOrGrant(t *testing.T) {
	db, s, path := bindTest(t)
	ctx := t.Context()
	d, b := fixture("same-observation-id")
	grant := Grant{ID: grantA, Issuer: issuer, Subscription: d.Subscription, Epoch: d.Epoch, Amount: 10, NotBefore: when, NotAfter: when.AddDate(0, 0, 1)}
	d.GrantID, b.Mode, b.Grant = grant.ID, Finite, &grant
	badReader := reader
	badReader.ID = "second-reader"
	errIs(t, s.Bind(ctx, badReader), ErrScope)
	_, err := s.Append(ctx, badReader, d, b)
	errIs(t, err, ErrScope)
	appendIs(t, ctx, s, reader, d, b, 1)
	oldBatch := pendingIs(t, s, issuer, 4, 1)
	if err := s.MarkSent(ctx, issuer, oldBatch); err != nil {
		t.Fatal(err)
	}
	if err := s.Fence(ctx, issuer); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, s = openTest(t, path)
	ackOld := Ack{Incarnation: issuer.Incarnation, Seq: "1"}
	errIs(t, s.Acknowledge(ctx, issuer, ackOld), ErrStale)
	errIs(t, s.MarkSent(ctx, issuer, oldBatch), ErrStale)
	errIs(t, s.Bind(ctx, reader), ErrStale)
	_, err = s.Append(ctx, reader, d, b)
	errIs(t, err, ErrStale)
	fresh := reader
	fresh.Issuer.Generation++
	errIs(t, s.Replace(ctx, issuer, fresh), ErrStale) // An incarnation is never rebound.
	fresh.Issuer.Incarnation = incB
	if err := s.Replace(ctx, issuer, fresh); err != nil {
		t.Fatal(err)
	}
	pendingIs(t, s, fresh.Issuer, 4)
	errIs(t, s.Acknowledge(ctx, fresh.Issuer, ackOld), ErrStale)
	errIs(t, s.Acknowledge(ctx, issuer, ackOld), ErrStale)
	errIs(t, s.Acknowledge(ctx, fresh.Issuer, Ack{Incarnation: fresh.Issuer.Incarnation, Seq: "1"}), ErrConflict)
	b.Issuer = fresh.Issuer
	_, err = s.Append(ctx, fresh, d, b)
	errIs(t, err, ErrStale) // Same subscription/epoch, wrong grant issuer.
	rebound := grant
	rebound.Issuer = fresh.Issuer
	b.Grant = &rebound
	_, err = s.Append(ctx, fresh, d, b)
	errIs(t, err, ErrStale) // A durable grant ID cannot be rebound either.
	d.GrantID, b.Mode, b.Grant = "", Unlimited, nil
	appendIs(t, ctx, s, fresh, d, b, 1)
	other := fresh
	other.Issuer.Chain = chainB
	if err := s.Bind(ctx, other); err != nil {
		t.Fatal(err)
	}
	b.Issuer = other.Issuer
	appendIs(t, ctx, s, other, d, b, 1) // Same incarnation string, different chain.
	errIs(t, s.Acknowledge(ctx, other.Issuer, Ack{Incarnation: other.Issuer.Incarnation, Seq: "1"}), ErrConflict)
	otherBatch := pendingIs(t, s, other.Issuer, 4, 1)
	pendingIs(t, s, fresh.Issuer, 4, 1)
	// This batch has identical wire fields to the fresh stream's batch, but
	// came from the other chain and cannot establish a sent ceiling here.
	errIs(t, s.MarkSent(ctx, fresh.Issuer, otherBatch), ErrScope)
	errIs(t, s.Acknowledge(ctx, fresh.Issuer, Ack{Incarnation: fresh.Issuer.Incarnation, Seq: "1"}), ErrConflict)
	var retained int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM managed_usage_outbox o JOIN managed_usage_cursor c
    ON o.chain=c.chain AND o.incarnation=c.incarnation
    WHERE o.chain=? AND o.incarnation=? AND o.seq>c.ack_seq`, issuer.Chain, issuer.Incarnation).Scan(&retained); err != nil || retained != 1 {
		t.Fatalf("predecessor unacked suffix: rows=%d err=%v", retained, err)
	}
}

func TestSQLiteWriteFailureRollsBackEventAndDebit(t *testing.T) {
	db, s, path := bindTest(t)
	ctx := t.Context()
	d, b := fixture("rollback-observation")
	grant := Grant{ID: grantA, Issuer: issuer, Subscription: d.Subscription, Epoch: d.Epoch, Amount: 10, NotBefore: when, NotAfter: when.AddDate(0, 0, 1)}
	d.GrantID, b.Mode, b.Grant = grant.ID, Finite, &grant
	execTest(t, db, `CREATE TRIGGER fixture_fail_cursor BEFORE UPDATE OF last_seq ON managed_usage_cursor
    WHEN NEW.chain = '`+chainA+`' AND NEW.last_seq = x'0000000000000001'
    BEGIN SELECT RAISE(ABORT, 'fixture forced rollback after event insert'); END`)
	if n, err := s.Append(ctx, reader, d, b); n != 0 || err == nil || !strings.Contains(err.Error(), "fixture forced rollback after event insert") {
		t.Fatalf("fault result = %d, %v", n, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, s = openTest(t, path)
	pendingIs(t, s, issuer, 4)
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM managed_usage_outbox`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed append left %d rows: %v", count, err)
	}
	execTest(t, db, `DROP TRIGGER fixture_fail_cursor`)
	appendIs(t, ctx, s, reader, d, b, 1)
	batch := pendingIs(t, s, issuer, 4, 1)
	if err := s.MarkSent(ctx, issuer, batch); err != nil {
		t.Fatal(err)
	}
	execTest(t, db, `CREATE TRIGGER fixture_ignore_ack BEFORE UPDATE OF ack_seq ON managed_usage_cursor
    WHEN NEW.chain = '`+chainA+`' BEGIN SELECT RAISE(IGNORE); END`)
	ack := Ack{Incarnation: issuer.Incarnation, Seq: "1"}
	errIs(t, s.Acknowledge(ctx, issuer, ack), ErrStorage)
	pendingIs(t, s, issuer, 4, 1)
	execTest(t, db, `DROP TRIGGER fixture_ignore_ack`)
	if err := s.Acknowledge(ctx, issuer, ack); err != nil {
		t.Fatal(err)
	}
	pendingIs(t, s, issuer, 4)
	appendIs(t, ctx, s, reader, d, b, 1)
	d.SourceID, d.Up, d.Down = "new-after-ack", 1, 0
	_, err := s.Append(ctx, reader, d, b)
	errIs(t, err, ErrConflict) // ACK did not restore the tranche budget.
}

func execTest(t *testing.T, db *sql.DB, stmt string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentSQLiteWritersPreserveSequenceAndDebit(t *testing.T) {
	_, first, path := bindTest(t)
	_, second := openTest(t, path)
	ctx := t.Context()
	const fresh = 16
	const retries = 16
	d, b := fixture("shared-sample")
	d.Up, d.Down, d.GrantID = 1, 0, grantA
	g := Grant{ID: d.GrantID, Issuer: issuer, Subscription: d.Subscription, Epoch: d.Epoch, Amount: fresh + 1, NotBefore: when, NotAfter: when.AddDate(0, 0, 1)}
	b.Mode, b.Grant = Finite, &g
	type result struct {
		id  string
		seq uint64
		err error
	}
	start := make(chan struct{})
	results := make(chan result, fresh+retries)
	var ready sync.WaitGroup
	ready.Add(fresh + retries)
	for j := range fresh + retries {
		go func(j int) {
			sample, store := d, first
			if j%2 != 0 {
				store = second
			}
			if j < fresh {
				sample.SourceID = fmt.Sprintf("sample-%d", j)
			}
			ready.Done()
			<-start
			seq, err := store.Append(ctx, reader, sample, b)
			results <- result{sample.SourceID, seq, err}
		}(j)
	}
	ready.Wait()
	close(start)
	byID := make(map[string]uint64)
	bySeq := make(map[uint64]string)
	for range fresh + retries {
		r := <-results
		if r.err != nil || r.seq == 0 {
			t.Fatalf("append %s: %d, %v", r.id, r.seq, r.err)
		}
		if prior := byID[r.id]; prior != 0 && prior != r.seq {
			t.Fatalf("sample %s got two sequences: %d and %d", r.id, prior, r.seq)
		}
		if prior := bySeq[r.seq]; prior != "" && prior != r.id {
			t.Fatalf("sequence %d used for %s and %s", r.seq, prior, r.id)
		}
		byID[r.id], bySeq[r.seq] = r.seq, r.id
	}
	want := make([]uint64, fresh+1)
	for j := range want {
		want[j] = uint64(j + 1)
	}
	pendingIs(t, second, issuer, fresh+retries, want...)
	d.SourceID = "over-budget"
	_, err := second.Append(ctx, reader, d, b)
	errIs(t, err, ErrConflict)
}

func TestSQLiteUnsignedOrderingAndSequenceExhaustion(t *testing.T) {
	db, s, _ := bindTest(t)
	const last = ^uint64(0)
	// Synthetic already-ACKed history; no need to insert 2^64 events to reach the boundary.
	execTest(t, db, `UPDATE managed_usage_cursor SET last_seq=x'fffffffffffffffd',
    sent_seq=x'fffffffffffffffd', ack_seq=x'fffffffffffffffd'`)
	if _, err := db.ExecContext(t.Context(), `UPDATE managed_usage_cursor SET sent_seq=0.5`); err == nil {
		t.Fatal("SQLite accepted a fractional cursor")
	}
	d, b := fixture("next")
	d.Up, d.Down = last, 0
	appendIs(t, t.Context(), s, reader, d, b, last-1)
	appendIs(t, t.Context(), s, reader, d, b, last-1)
	d.SourceID = "final"
	appendIs(t, t.Context(), s, reader, d, b, last)
	d.SourceID = "overflow"
	_, err := s.Append(t.Context(), reader, d, b)
	errIs(t, err, ErrOverflow)
	batch := pendingIs(t, s, issuer, 4, last-1, last)
	wire, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	text := string(wire)
	if !strings.Contains(text, `"firstSeq":"18446744073709551614"`) || !strings.Contains(text, `"upBytes":"18446744073709551615"`) || strings.Contains(text, `"grantId"`) || strings.Contains(text, d.SourceID) {
		t.Fatalf("not CE decimal strings and omitted grant: %s", text)
	}
	if err := s.MarkSent(t.Context(), issuer, batch); err != nil {
		t.Fatal(err)
	}
	if err := s.Acknowledge(t.Context(), issuer, Ack{Incarnation: issuer.Incarnation, Seq: "18446744073709551615"}); err != nil {
		t.Fatal(err)
	}
	pendingIs(t, s, issuer, 4)
}
