package usage

import (
	"database/sql"
	"testing"
	"time"
)

func cursorIs(t *testing.T, db *sql.DB, i Issuer, wantState int, wantLast, wantSent, wantAck dbUint) {
	t.Helper()
	var state int
	var last, sent, ack dbUint
	err := db.QueryRowContext(t.Context(), `SELECT state,last_seq,sent_seq,ack_seq FROM managed_usage_cursor
    WHERE chain=? AND incarnation=?`, i.Chain, i.Incarnation).Scan(&state, &last, &sent, &ack)
	if err != nil || state != wantState || last != wantLast || sent != wantSent || ack != wantAck {
		t.Fatalf("cursor = (%d,%d,%d,%d), %v; want (%d,%d,%d,%d)", state, last, sent, ack, err, wantState, wantLast, wantSent, wantAck)
	}
}

func TestSQLiteReplacementUsesRetiredGenerationHistoryAfterReopen(t *testing.T) {
	db, s, path := bindTest(t)
	ctx := t.Context()
	d, b := fixture("sample-on-original-stream")
	appendIs(t, ctx, s, reader, d, b, 1)
	middle := Reader{Issuer: Issuer{Chain: chainA, Node: nodeB, Assignment: assignmentB, Incarnation: incB, Generation: 99}, ID: reader.ID}
	if err := s.Replace(ctx, issuer, middle); err != nil {
		t.Fatal(err)
	}
	b.Issuer, d.SourceID = middle.Issuer, "sample-on-middle-stream"
	appendIs(t, ctx, s, middle, d, b, 1)
	if err := s.MarkSent(ctx, middle.Issuer, pendingIs(t, s, middle.Issuer, 1, 1)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, s = openTest(t, path)
	back := reader
	back.Issuer.Incarnation, back.Issuer.Generation = incC, 6
	errIs(t, s.Replace(ctx, middle.Issuer, back), ErrStale)
	cursorIs(t, db, issuer, retired, 1, 0, 0)
	cursorIs(t, db, middle.Issuer, active, 1, 1, 0)
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM managed_usage_cursor WHERE incarnation=?`, incC).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rollback incarnation persisted: rows=%d err=%v", count, err)
	}
	pendingIs(t, s, middle.Issuer, 1, 1)
	// The still-current middle stream can ACK after the refused transition.
	if err := s.Acknowledge(ctx, middle.Issuer, Ack{Incarnation: incB, Seq: "1"}); err != nil {
		t.Fatal(err)
	}
	back.Issuer.Generation = 7 // Equal to A/X's high-water, not B/Y's 99.
	if err := s.Replace(ctx, middle.Issuer, back); err != nil {
		t.Fatal(err)
	}
	cursorIs(t, db, middle.Issuer, retired, 1, 1, 1)
	cursorIs(t, db, back.Issuer, active, 0, 0, 0)
	b.Issuer, d.SourceID = back.Issuer, "sample-on-new-stream"
	appendIs(t, ctx, s, back, d, b, 1)
}

func TestSQLiteRecoversNextUnsentSliceWithoutInferringAckAfterReopen(t *testing.T) {
	db, s, path := bindTest(t)
	ctx := t.Context()
	for _, source := range []string{"first-event", "second-event"} {
		d, b := fixture(source)
		if _, err := s.Append(ctx, reader, d, b); err != nil {
			t.Fatal(err)
		}
	}
	original := pendingIs(t, s, issuer, 2, 1, 2)
	// The server committed the original handoff and returns its cumulative
	// ACK2 even on retransmission of event 1. The local process died before
	// recording MarkSent, so reopen expecting no locally proven handoff.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, s = openTest(t, path)
	cursorIs(t, db, issuer, active, 2, 0, 0)
	ack2 := Ack{Incarnation: incA, Seq: "2"}
	first := pendingIs(t, s, issuer, 1, 1)
	forged := first
	forged.Events = append([]Event(nil), original.Events...)
	errIs(t, s.MarkSent(ctx, issuer, forged), ErrConflict)
	cursorIs(t, db, issuer, active, 2, 0, 0)
	if err := s.MarkSent(ctx, issuer, first); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		errIs(t, s.Acknowledge(ctx, issuer, ack2), ErrConflict)
		pendingIs(t, s, issuer, 1, 1)
		cursorIs(t, db, issuer, active, 2, 1, 0)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, s = openTest(t, path)
	recovery, err := s.PendingUnsent(ctx, issuer, 1)
	if err != nil || recovery.FirstSeq != 2 || len(recovery.Events) != 1 || recovery.Events[0] != original.Events[1] {
		t.Fatalf("recovery = %#v, %v; want exact event 2 only", recovery, err)
	}
	pendingIs(t, s, issuer, 2, 1, 2) // Selection is not ACK or sent.
	errIs(t, s.Acknowledge(ctx, issuer, ack2), ErrConflict)
	if err := s.MarkSent(ctx, issuer, recovery); err != nil {
		t.Fatal(err)
	}
	cursorIs(t, db, issuer, active, 2, 2, 0)
	pendingIs(t, s, issuer, 2, 1, 2)
	if empty, err := s.PendingUnsent(ctx, issuer, 1); err != nil || len(empty.Events) != 0 {
		t.Fatalf("nothing unsent: %#v, %v", empty, err)
	}
	if err := s.Acknowledge(ctx, issuer, ack2); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, s = openTest(t, path)
	cursorIs(t, db, issuer, active, 2, 2, 2)
	pendingIs(t, s, issuer, 2)
}

func TestSQLiteRejectsMalformedC0IDsBeforePersistence(t *testing.T) {
	db, s, path := bindTest(t)
	ctx := t.Context()
	bad := reader
	bad.Issuer.Chain, bad.Issuer.Incarnation = "chain-b", "inc-a"
	errIs(t, s.Bind(ctx, bad), ErrInvalid)
	bad = reader
	bad.Issuer.Incarnation = "inc-a"
	errIs(t, s.Replace(ctx, issuer, bad), ErrInvalid)
	d, b := fixture("opaque/sample-id")
	d.Subscription, b.Subscription = "subscription-a", "subscription-a"
	n, err := s.Append(ctx, reader, d, b)
	if n != 0 || err != ErrInvalid {
		t.Fatalf("malformed subscription append = %d, %v", n, err)
	}
	d.Subscription, b.Subscription = subA, subA
	g := Grant{ID: "grant-a", Issuer: issuer, Subscription: subA, Epoch: b.Epoch, Amount: 10, NotBefore: when, NotAfter: when.Add(time.Hour)}
	b.Mode, b.Grant, d.GrantID = Finite, &g, g.ID
	n, err = s.Append(ctx, reader, d, b)
	if n != 0 || err != ErrInvalid {
		t.Fatalf("malformed grant append = %d, %v", n, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, s = openTest(t, path)
	cursorIs(t, db, issuer, active, 0, 0, 0)
	var cursors, events int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM managed_usage_cursor),
    (SELECT count(*) FROM managed_usage_outbox)`).Scan(&cursors, &events); err != nil || cursors != 1 || events != 0 {
		t.Fatalf("malformed persistence: cursor rows=%d event rows=%d err=%v", cursors, events, err)
	}
	g.ID, d.GrantID = grantA, grantA
	appendIs(t, ctx, s, reader, d, b, 1)
	batch := pendingIs(t, s, issuer, 1, 1)
	if err := s.MarkSent(ctx, issuer, batch); err != nil {
		t.Fatal(err)
	}
	errIs(t, s.Acknowledge(ctx, issuer, Ack{Incarnation: "inc-a", Seq: "1"}), ErrInvalid)
	cursorIs(t, db, issuer, active, 1, 1, 0)
	if err := s.Acknowledge(ctx, issuer, Ack{Incarnation: incA, Seq: "1"}); err != nil {
		t.Fatal(err)
	}
	cursorIs(t, db, issuer, active, 1, 1, 1)
}
