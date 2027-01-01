package pgread_test

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
)

// Transaction-level tests of SetProfileAvailability over the scripted driver
// from store_test.go. Evidence bytes are encoded here, independently of the
// writer, from separately built BEFORE and AFTER fixtures.

type avSlots [2][][]driver.Value // per scope (list, config): result rows

// avWorld scripts the reads of one call: latest reads are served pre for the
// first two (list, config) and post for the next two; exact reads in scope order.
type avWorld struct {
	pre, post, exact avSlots
	insert           func(i int) (int64, error) // i counts inserts; nil = 1 row each
}

type avEv struct{ bl, bc, al, ac []byte }

func avEncode(t *testing.T) avEv {
	t.Helper()
	b, a := avFixture(), avFixture()
	for _, v := range []*avCall{&a} {
		avProfile(&v.list, func(p *feed.Profile) { p.Availability = "UNAVAILABLE" })
		avProfile(&v.config, func(p *feed.Profile) { p.Availability = "UNAVAILABLE" })
	}
	enc := func(c avCall, list bool, seq int64) []byte {
		v := c.config
		if list {
			v = c.list
		}
		raw, err := pgread.EncodeCheckpoint(v, c.cov, seq)
		if err != nil || len(raw) == 0 {
			t.Fatalf("encode: %v", err)
		}
		return raw
	}
	return avEv{enc(b, true, 1), enc(b, false, 1), enc(a, true, 2), enc(a, false, 2)}
}

func avLatest(seq any, ev any) [][]driver.Value { return [][]driver.Value{{seq, false, ev, false}} }
func avExact(seq any, ev any) [][]driver.Value  { return [][]driver.Value{{seq, false, ev}} }

// avTransition is the live state: both scopes at (1, before), AFTER read back.
func avTransition(e avEv) avWorld {
	return avWorld{
		pre:   avSlots{avLatest(int64(1), e.bl), avLatest(int64(1), e.bc)},
		exact: avSlots{avExact(int64(1), e.bl), avExact(int64(1), e.bc)},
		post:  avSlots{avLatest(int64(2), e.al), avLatest(int64(2), e.ac)},
	}
}

func avReplay(e avEv) avWorld {
	w := avTransition(e)
	w.pre = avSlots{avLatest(int64(2), e.al), avLatest(int64(2), e.ac)}
	return w
}

func avScript(w avWorld) *stDB {
	var lat, ex, ins int
	return &stDB{
		query: func(q string, _ int) ([]string, [][]driver.Value, error) {
			if stInsert.MatchString(q) {
				return nil, nil, errors.New("insert as query")
			}
			if len(q) > 0 && contains(q, "prior_withdrawal") {
				k := lat
				lat++
				src := w.pre
				if k >= 2 {
					src = w.post
				}
				return []string{"sequence_no", "withdrawn", "evidence", "prior_withdrawal"}, src[k%2], nil
			}
			k := ex
			ex++
			return []string{"sequence_no", "withdrawn", "evidence"}, w.exact[k%2], nil
		},
		exec: func(q string, _ int) (int64, error) {
			if !stInsert.MatchString(q) {
				return 0, errors.New("unexpected exec")
			}
			i := ins
			ins++
			if w.insert != nil {
				return w.insert(i)
			}
			return 1, nil
		},
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func avInserts(d *stDB) (n int) {
	for _, q := range d.stmts {
		if stInsert.MatchString(q) {
			n++
		}
	}
	return
}

func avSerializable(t *testing.T, name string, d *stDB) {
	t.Helper()
	if d.level != driver.IsolationLevel(sql.LevelSerializable) {
		t.Errorf("%s: isolation %v, want serializable", name, d.level)
	}
}

func TestProfileAvailabilityStoreCommitsLiveTransitionAndExactReplay(t *testing.T) {
	ctx, cancel := avLive()
	defer cancel()
	e := avEncode(t)
	for _, c := range []struct {
		name string
		w    avWorld
		ins  int
	}{{"live transition", avTransition(e), 2}, {"exact replay", avReplay(e), 0}} {
		d := avScript(c.w)
		if err := avRun(t, ctx, stOpen(t, d), avFixture()); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if n := d.counts(); n.commits != 1 || n.begins != 1 {
			t.Errorf("%s: %+v", c.name, n)
		}
		if got := avInserts(d); got != c.ins {
			t.Errorf("%s: %d inserts, want %d", c.name, got, c.ins)
		}
		avSerializable(t, c.name, d)
	}
}

func TestProfileAvailabilityStoreRefusalsRollBack(t *testing.T) {
	ctx, cancel := avLive()
	defer cancel()
	e := avEncode(t)
	wd := func(seq int64, ev []byte, withdrawn, prior bool) [][]driver.Value {
		return [][]driver.Value{{seq, withdrawn, ev, prior}}
	}
	cases := []struct {
		name string
		mut  func(w *avWorld)
		ins  int
	}{
		{"mixed list before config after", func(w *avWorld) { w.pre[1] = avLatest(int64(2), e.ac) }, 0},
		{"mixed list after config before", func(w *avWorld) { w.pre[0] = avLatest(int64(2), e.al) }, 0},
		{"latest withdrawn", func(w *avWorld) { w.pre[0] = wd(1, e.bl, true, true) }, 0},
		{"historical withdrawal", func(w *avWorld) { w.pre[1] = wd(1, e.bc, false, true) }, 0},
		{"stale sequence behind", func(w *avWorld) { w.pre = avSlots{avLatest(int64(0), e.bl), avLatest(int64(0), e.bc)} }, 0},
		{"stale sequence ahead", func(w *avWorld) { w.pre = avSlots{avLatest(int64(3), e.al), avLatest(int64(3), e.ac)} }, 0},
		{"before evidence differs", func(w *avWorld) { w.pre[0] = avLatest(int64(1), e.bc) }, 0},
		{"replay wrong after", func(w *avWorld) { *w = avReplay(e); w.pre[1] = avLatest(int64(2), e.bc) }, 0},
		{"replay previous row mismatch", func(w *avWorld) { *w = avReplay(e); w.exact[1] = avExact(int64(1), e.ac) }, 0},
		{"previous row mismatch", func(w *avWorld) { w.exact[0] = avExact(int64(1), e.bc) }, 0},
		{"previous row missing", func(w *avWorld) { w.exact[1] = nil }, 0},
		{"previous row withdrawn", func(w *avWorld) { w.exact[0] = [][]driver.Value{{int64(1), true, e.bl}} }, 0},
		{"no latest rows list", func(w *avWorld) { w.pre[0] = nil }, 0},
		{"no latest rows config", func(w *avWorld) { w.pre[1] = nil }, 0},
		{"two latest rows", func(w *avWorld) { w.pre[0] = append(avLatest(int64(1), e.bl), avLatest(int64(1), e.bl)...) }, 0},
		{"wrong type sequence", func(w *avWorld) { w.pre[0] = avLatest("1", e.bl) }, 0},
		{"wrong type evidence", func(w *avWorld) { w.pre[0] = avLatest(int64(1), string(e.bl)) }, 0},
		{"wrong type withdrawn", func(w *avWorld) { w.pre[0] = [][]driver.Value{{int64(1), int64(0), e.bl, false}} }, 0},
		{"wrong type exact sequence", func(w *avWorld) { w.exact[0] = avExact("1", e.bl) }, 0},
		{"first insert no row", func(w *avWorld) { w.insert = func(int) (int64, error) { return 0, nil } }, 1},
		{"second insert no row", func(w *avWorld) {
			w.insert = func(i int) (int64, error) { return int64(1 - i), nil }
		}, 2},
		{"second insert error", func(w *avWorld) {
			w.insert = func(i int) (int64, error) {
				if i == 1 {
					return 0, errors.New("duplicate key secret")
				}
				return 1, nil
			}
		}, 2},
		{"insert touched two rows", func(w *avWorld) { w.insert = func(int) (int64, error) { return 2, nil } }, 1},
		{"post-read wrong evidence", func(w *avWorld) { w.post[1] = avLatest(int64(2), e.bc) }, 2},
		{"post-read wrong sequence", func(w *avWorld) { w.post[0] = avLatest(int64(3), e.al) }, 2},
		{"post-read no rows", func(w *avWorld) { w.post[0] = nil }, 2},
		{"post-read withdrawn", func(w *avWorld) { w.post[1] = wd(2, e.ac, true, true) }, 2},
	}
	for _, c := range cases {
		w := avTransition(e)
		c.mut(&w)
		d := avScript(w)
		err := avRun(t, ctx, stOpen(t, d), avFixture())
		if err != feed.ErrUntrustedSnapshot || errors.Unwrap(err) != nil {
			t.Errorf("%s: got %v, want exactly ErrUntrustedSnapshot", c.name, err)
		}
		d.waitRollback(t)
		if n := d.counts(); n.commits != 0 {
			t.Errorf("%s: committed: %+v", c.name, n)
		}
		if got := avInserts(d); got != c.ins {
			t.Errorf("%s: %d inserts, want %d", c.name, got, c.ins)
		}
		avSerializable(t, c.name, d)
	}
}

func TestProfileAvailabilityStoreCommitErrorIsFixedRefusal(t *testing.T) {
	ctx, cancel := avLive()
	defer cancel()
	e := avEncode(t)
	for name, w := range map[string]avWorld{"transition": avTransition(e), "replay": avReplay(e)} {
		d := avScript(w)
		d.commitErr = errors.New("commit failed: secret detail")
		err := avRun(t, ctx, stOpen(t, d), avFixture())
		if err != feed.ErrUntrustedSnapshot || errors.Unwrap(err) != nil {
			t.Errorf("%s: got %v, want exactly ErrUntrustedSnapshot", name, err)
		}
		if n := d.counts(); n.commits != 1 {
			t.Errorf("%s: %+v", name, n)
		}
		avSerializable(t, name, d)
	}
}
