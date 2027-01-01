package pgread_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// scProof is a proof from its own valid world (no pending duration, so the
// expiry is stored) plus the exact stored rows a faithful database would return.
func scProof(t *testing.T) (pgread.UsageProof, func(...pgusage.Reporter) [][]driver.Value) {
	t.Helper()
	w := upBase()
	w.rc.Header.PendingDurationMs = ""
	_, tx := upOpen(t, upConfirmSteps("10", "7")...)
	p, err := pgread.ConfirmUsage(context.Background(), tx, w.key, &w.rc, w.cov)
	if err != nil || upZero(p) {
		t.Fatalf("proof: %v", err)
	}
	ns := func(x time.Time) string { return strconv.FormatInt(x.UnixNano(), 10) }
	rows := func(rs ...pgusage.Reporter) [][]driver.Value {
		var out [][]driver.Value
		for _, r := range rs {
			out = append(out, []driver.Value{stRef, int64(11), "5", "1000", nil,
				ns(upT0), ns(upT0.Add(10 * time.Minute)), ns(upT0.Add(48 * time.Hour)),
				int64(10), int64(7), upObs.UnixNano(),
				r.Chain, r.Incarnation, r.Node, r.Assignment, int64(r.Generation), int64(r.MinAck)})
		}
		return out
	}
	return p, rows
}

func scDB(commitErr error, rows [][]driver.Value) *stDB {
	return &stDB{
		commitErr: commitErr,
		exec:      func(string, int) (int64, error) { return 1, nil },
		query: func(string, int) ([]string, [][]driver.Value, error) {
			return make([]string, 17), rows, nil
		},
	}
}

func scInserts(d *stDB) (proj, usage int) {
	for _, q := range d.stmts {
		if stIsProjectionInsert(q) {
			proj++
		}
		if stIsUsageInsert(q) {
			usage++
		}
	}
	return
}

func TestRecordUsageCommitsOnceWhenVerified(t *testing.T) {
	p, rows := scProof(t)
	d := scDB(nil, rows(upReporters()...))
	if err := pgread.RecordUsage(context.Background(), stOpen(t, d), p, stRef); err != nil {
		t.Fatalf("got %v", err)
	}
	if c := d.counts(); c.opened != 1 || c.commits != 1 || c.rollbacks != 0 {
		t.Fatalf("counts %+v", c)
	}
	if pr, us := scInserts(d); pr != 1 || us != 1 || len(d.stmts) != 3 {
		t.Fatalf("projection=%d usage=%d stmts=%d", pr, us, len(d.stmts))
	}
	stNoOverwrite(t, d)
}

func TestRecordUsageAmbiguousCommitIsFixedError(t *testing.T) {
	p, rows := scProof(t)
	boom := errors.New("commit secret cause")
	d := scDB(boom, rows(upReporters()...))
	err := pgread.RecordUsage(context.Background(), stOpen(t, d), p, stRef)
	stFailed(t, "commit error", err)
	if errors.Is(err, boom) {
		t.Fatal("cause leaked")
	}
	// Commit was genuinely reached and attempted exactly once: the scripted
	// rows passed full verification, and it was not an early refusal/rollback.
	if c := d.counts(); c.opened != 1 || c.commits != 1 || c.rollbacks != 0 {
		t.Fatalf("counts %+v", c)
	}
	if pr, us := scInserts(d); pr != 1 || us != 1 || len(d.stmts) != 3 {
		t.Fatalf("projection=%d usage=%d stmts=%d", pr, us, len(d.stmts))
	}
}

func TestRecordUsageRefusesBadRosterBeforeCommit(t *testing.T) {
	p, rows := scProof(t)
	rs := upReporters()
	cases := map[string][][]driver.Value{
		"one of two reporters": rows(rs[0]),
		"duplicate reporter":   rows(rs[0], rs[0]),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			d := scDB(nil, r)
			stFailed(t, name, pgread.RecordUsage(context.Background(), stOpen(t, d), p, stRef))
			if c := d.counts(); c.commits != 0 || c.rollbacks != 1 {
				t.Fatalf("counts %+v", c)
			}
		})
	}
}
