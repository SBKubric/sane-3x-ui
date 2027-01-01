package ratebucket

import (
	"sync"
	"testing"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
)

func rbmNew(t *testing.T, clk *raClock) *Limiter {
	t.Helper()
	// Same rate for every cell, so only identity can distinguish them.
	return raNew(t, clk, 1000, raCells(raSh(100), raSh(100), raSh(100)))
}

func TestRateBucketMatchesIdentity(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := rbmNew(t, clk)
	scope := raScope(f.Down)
	calls := clk.count()

	cases := []struct {
		name  string
		scope f.Scope
		gen   string
		b     f.Binding
		want  bool
	}{
		{"vless A", scope, "gen", f.Binding{Alias: raA1, Subscription: "A"}, true},
		{"second alias same subscription", scope, "gen", f.Binding{Alias: raA2, Subscription: "A"}, true},
		{"mixed protocol", scope, "gen", f.Binding{Alias: raAW, Subscription: "A"}, true},
		{"other user same rates", scope, "gen", f.Binding{Alias: raB1, Subscription: "B"}, true},
		{"alias under other subscription", scope, "gen", f.Binding{Alias: raA1, Subscription: "B"}, false},
		{"other user's alias under A", scope, "gen", f.Binding{Alias: raB1, Subscription: "A"}, false},
		{"protocol swapped", scope, "gen", f.Binding{Alias: f.Alias{Protocol: f.WG, Name: "a1"}, Subscription: "A"}, false},
		{"B has no WG", scope, "gen", f.Binding{Alias: f.Alias{Protocol: f.WG, Name: "b1"}, Subscription: "B"}, false},
		{"unknown alias", scope, "gen", f.Binding{Alias: f.Alias{Protocol: f.VLESS, Name: "zz"}, Subscription: "A"}, false},
		{"unknown subscription", scope, "gen", f.Binding{Alias: raA1, Subscription: "Z"}, false},
		{"case differs", scope, "gen", f.Binding{Alias: raA1, Subscription: "a"}, false},
		{"padded name", scope, "gen", f.Binding{Alias: f.Alias{Protocol: f.VLESS, Name: " a1"}, Subscription: "A"}, false},
		{"padded subscription", scope, "gen", f.Binding{Alias: raA1, Subscription: "A "}, false},
		{"technical alias", scope, "gen", f.Binding{Alias: raTech, Technical: true}, false},
		{"technical flag on user", scope, "gen", f.Binding{Alias: raA1, Subscription: "A", Technical: true}, false},
		{"technical with subscription", scope, "gen", f.Binding{Alias: raTech, Subscription: "A"}, false},
		{"zero binding", scope, "gen", f.Binding{}, false},
		{"no subscription", scope, "gen", f.Binding{Alias: raA1}, false},
		{"wrong direction", raScope(f.Up), "gen", f.Binding{Alias: raA1, Subscription: "A"}, false},
		{"wrong chain", f.Scope{Key: f.Key{Chain: "other", Direction: f.Down}, Real: "real"}, "gen", f.Binding{Alias: raA1, Subscription: "A"}, false},
		{"wrong real", f.Scope{Key: scope.Key, Real: "other"}, "gen", f.Binding{Alias: raA1, Subscription: "A"}, false},
		{"zero scope", f.Scope{}, "gen", f.Binding{Alias: raA1, Subscription: "A"}, false},
		{"wrong generation", scope, "gen2", f.Binding{Alias: raA1, Subscription: "A"}, false},
		{"empty generation", scope, "", f.Binding{Alias: raA1, Subscription: "A"}, false},
	}
	for _, c := range cases {
		if got := l.Matches(c.scope, c.gen, c.b); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	if clk.count() != calls {
		t.Fatalf("Matches read the clock: %d -> %d", calls, clk.count())
	}
}

func TestRateBucketMatchesInvalidReceiver(t *testing.T) {
	b := f.Binding{Alias: raA1, Subscription: "A"}
	var nilL *Limiter
	if nilL.Matches(raScope(f.Down), "gen", b) {
		t.Fatal("nil limiter matched")
	}
	if (&Limiter{}).Matches(raScope(f.Down), "gen", b) {
		t.Fatal("zero limiter matched")
	}
	var zero Limiter
	if zero.Matches(raScope(f.Down), "gen", b) {
		t.Fatal("zero value matched")
	}
}

func TestRateBucketMatchesIndependentOfCredit(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := rbmNew(t, clk)
	b := f.Binding{Alias: raA1, Subscription: "A"}
	clk.set(raT0 + raSec)
	raAdmit(t, l, raA1, 50, 50)
	calls := clk.count()
	if !l.Matches(raScope(f.Down), "gen", b) {
		t.Fatal("no match")
	}
	// Matches neither refills nor debits.
	if clk.count() != calls {
		t.Fatal("Matches read the clock")
	}
	raAdmit(t, l, raA1, 1000, 50)
}

func TestRateBucketMatchesFromClockAndConcurrent(t *testing.T) {
	var l *Limiter
	var ok bool
	clk := &raClock{ns: raT0}
	cfgNow := func() uint64 {
		if l != nil {
			// Re-entered while the limiter's mutex is held by Admit.
			ok = l.Matches(raScope(f.Down), "gen", f.Binding{Alias: raA1, Subscription: "A"})
		}
		return clk.now()
	}
	var err error
	l, err = New(raCfg(), "gen", raCells(raSh(100), raSh(100), raSh(100)), 1000, cfgNow)
	if err != nil {
		t.Fatal(err)
	}
	clk.set(raT0 + raSec)
	if _, err := l.Admit(raA1, 10); err != nil || !ok {
		t.Fatalf("clock-reentrant Matches: ok=%v err=%v", ok, err)
	}

	l2 := rbmNew(t, &raClock{ns: raT0})
	bs := []f.Binding{{Alias: raA1, Subscription: "A"}, {Alias: raB1, Subscription: "B"}, {Alias: raAW, Subscription: "A"}}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < 200; n++ {
				if !l2.Matches(raScope(f.Down), "gen", bs[(i+n)%len(bs)]) {
					t.Error("concurrent mismatch")
					return
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestRateBucketMatchesNonnilBucketRequired(t *testing.T) {
	l := rbmNew(t, &raClock{ns: raT0})
	b := f.Binding{Alias: raA1, Subscription: "A"}
	key := g.Key{Subscription: "A", Protocol: f.VLESS}
	// Corrupt a private copy: a missing cell must not match by presence alone.
	cp := &Limiter{s: &state{scope: l.s.scope, generation: l.s.generation, now: l.s.now,
		aliases: map[f.Alias]*bucket{raA1: nil}, cells: map[g.Key]*bucket{key: nil}}}
	if cp.Matches(raScope(f.Down), "gen", b) {
		t.Fatal("nil buckets matched")
	}
	// Equal-valued but distinct buckets must not match either.
	cp.s.aliases[raA1] = &bucket{}
	cp.s.cells[key] = &bucket{}
	if cp.Matches(raScope(f.Down), "gen", b) {
		t.Fatal("distinct equal buckets matched")
	}
}
