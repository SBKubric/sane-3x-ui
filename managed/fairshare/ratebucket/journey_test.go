package ratebucket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
)

var (
	rjA1 = f.Alias{Protocol: f.VLESS, Name: "a1"}
	rjA2 = f.Alias{Protocol: f.VLESS, Name: "a2"}
	rjAW = f.Alias{Protocol: f.WG, Name: "aw"}
	rjB1 = f.Alias{Protocol: f.VLESS, Name: "b1"}

	rjScope = f.Scope{Key: f.Key{Chain: "rj-chain", Direction: f.Down}, Real: "rj-real"}
)

func rjCfg() f.DirectionConfig {
	return f.DirectionConfig{
		Scope:       rjScope,
		CapacityBps: f.Bytes(100),
		Bindings: []f.Binding{
			{Alias: rjA1, Subscription: "A"},
			{Alias: rjA2, Subscription: "A"},
			{Alias: rjAW, Subscription: "A"},
			{Alias: rjB1, Subscription: "B"},
		},
	}
}

func rjInitial() []g.Cell {
	u := g.Limit{Unshaped: true}
	return []g.Cell{
		{Key: g.Key{Subscription: "A", Protocol: f.VLESS}, Limit: u},
		{Key: g.Key{Subscription: "A", Protocol: f.WG}, Limit: u},
		{Key: g.Key{Subscription: "B", Protocol: f.VLESS}, Limit: u},
	}
}

// rjExec wraps the real Limiter, counting calls and optionally losing the
// reply of one successful Apply.
type rjExec struct {
	lim      *Limiter
	loseNext bool
	applies  int
	inspects int
}

func (e *rjExec) Apply(ctx context.Context, cmd g.Command) (g.Evidence, error) {
	e.applies++
	ev, err := e.lim.Apply(ctx, cmd)
	if e.loseNext {
		e.loseNext = false
		return g.Evidence{}, errors.New("rj: reply lost")
	}
	return ev, err
}

func (e *rjExec) Inspect(ctx context.Context, cmd g.Command) (g.Evidence, error) {
	e.inspects++
	return e.lim.Inspect(ctx, cmd)
}

type rjRig struct {
	clk atomic.Uint64
	lim *Limiter
	ex  *rjExec
	gov *g.Governor
	ctx context.Context
}

func rjNewRig(t *testing.T) *rjRig {
	t.Helper()
	r := &rjRig{ctx: context.Background()}
	lim, err := New(rjCfg(), "rj-gen", rjInitial(), 100, r.clk.Load)
	if err != nil {
		t.Fatalf("ratebucket.New: %v", err)
	}
	r.lim = lim
	r.ex = &rjExec{lim: lim}
	gov, err := g.New(rjCfg(), "rj-gen", rjInitial(), r.ex)
	if err != nil {
		t.Fatalf("governor.New: %v", err)
	}
	r.gov = gov
	return r
}

func rjObs(k, a1, a2, aw, b uint64) *c.Observation {
	return rjObsOA(k, [4]uint64{a1, a2, aw, b}, [4]uint64{a1, a2, aw, b})
}

// rjObsOA builds an observation whose offered and achieved bytes differ.
// Order: a1, a2, aw, b1.
func rjObsOA(k uint64, offered, achieved [4]uint64) *c.Observation {
	end := k * f.TickNS
	iv := c.Interval{Scope: rjScope, StartNS: end - f.TickNS, EndNS: end}
	obs := &c.Observation{Interval: iv, Complete: true, Expected: []c.Flow{}}
	for _, row := range []struct {
		id    string
		alias f.Alias
		n     int
	}{{"fa1", rjA1, 0}, {"fa2", rjA2, 1}, {"faw", rjAW, 2}, {"fb1", rjB1, 3}} {
		fl := c.Flow{ID: row.id, Alias: row.alias}
		obs.Expected = append(obs.Expected, fl)
		obs.Reads = append(obs.Reads, c.FlowRead{Flow: fl, Interval: iv, OfferedB: offered[row.n], AchievedB: achieved[row.n]})
	}
	return obs
}

// tickOA is tick with distinct offered and achieved counts (a1, a2, aw, b1).
func (r *rjRig) tickOA(k uint64, offered, achieved [4]uint64) (g.Result, error) {
	r.clk.Store(k * f.TickNS)
	return r.gov.Tick(r.ctx, k*f.TickNS, rjObsOA(k, offered, achieved))
}

// tick advances the simulated clock to second k, then runs the real governor.
func (r *rjRig) tick(k, a1, a2, aw, b uint64) (g.Result, error) {
	r.clk.Store(k * f.TickNS)
	return r.gov.Tick(r.ctx, k*f.TickNS, rjObs(k, a1, a2, aw, b))
}

// warm runs ticks 1..6 (A: VLESS only, 50 B/s; B: 50 B/s) and checks the unshaped phase.
func (r *rjRig) warm(t *testing.T) {
	t.Helper()
	for k := uint64(1); k <= 6; k++ {
		res, err := r.tick(k, 25, 25, 0, 50)
		if err != nil {
			t.Fatalf("tick %d: %v", k, err)
		}
		want := g.Held
		if k >= 5 {
			want = g.Unchanged
		}
		if res.Execution.State != want {
			t.Fatalf("tick %d: state %q, want %q", k, res.Execution.State, want)
		}
	}
	if r.ex.applies != 0 {
		t.Fatalf("unshaped phase wrote %d commands", r.ex.applies)
	}
}

func rjCheckCell(t *testing.T, cells []g.Cell, i int, unshaped bool, bps uint64) {
	t.Helper()
	if i >= len(cells) {
		t.Fatalf("cell %d missing in %d cells", i, len(cells))
	}
	l := cells[i].Limit
	if l.Unshaped != unshaped || l.Bps.Cmp(f.Bytes(bps)) != 0 {
		t.Fatalf("cell %v: unshaped=%v bps=%s, want unshaped=%v bps=%d", cells[i].Key, l.Unshaped, l.Bps.String(), unshaped, bps)
	}
}

func rjAdmit(t *testing.T, l *Limiter, a f.Alias, req, want uint64) {
	t.Helper()
	n, err := l.Admit(a, req)
	if err != nil || n != want {
		t.Fatalf("Admit(%v,%d) = %d,%v; want %d,nil", a, req, n, err, want)
	}
}

func rjAdmitAll(t *testing.T, l *Limiter, a f.Alias, req uint64, want bool) {
	t.Helper()
	ok, err := l.AdmitAll(a, req)
	if err != nil || ok != want {
		t.Fatalf("AdmitAll(%v,%d) = %v,%v; want %v,nil", a, req, ok, err, want)
	}
}

func rjPayload(seed byte, n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = seed + byte(i)
	}
	return p
}

// rjTCP sends each part on its own real loopback connection; an independent
// reader per connection reads to EOF. It returns what each reader received.
func rjTCP(t *testing.T, parts ...[]byte) [][]byte {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := ln.(*net.TCPListener).SetDeadline(deadline); err != nil {
		t.Fatalf("listener deadline: %v", err)
	}
	// Payloads are tiny, so loopback socket buffers hold them: the sender
	// can write and close before the receiver accepts, without goroutines.
	// The receiver is still independent: it reads its own connection to EOF.
	var got [][]byte
	for _, p := range parts {
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if err := conn.SetDeadline(deadline); err != nil {
			conn.Close()
			t.Fatalf("sender deadline: %v", err)
		}
		if len(p) > 0 {
			if _, err := conn.Write(p); err != nil {
				conn.Close()
				t.Fatalf("write: %v", err)
			}
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("sender close: %v", err)
		}
		srv, err := ln.Accept()
		if err != nil {
			t.Fatalf("accept: %v", err)
		}
		if err := srv.SetDeadline(deadline); err != nil {
			srv.Close()
			t.Fatalf("receiver deadline: %v", err)
		}
		b, err := io.ReadAll(srv)
		srv.Close()
		if err != nil {
			t.Fatalf("reader: %v", err)
		}
		got = append(got, b)
	}
	return got
}

func rjTotal(parts [][]byte) []byte { return bytes.Join(parts, nil) }

func TestRateBucketJourneyShapedStreamsAndDatagrams(t *testing.T) {
	r := rjNewRig(t)
	r.warm(t)

	// Unshaped phase: whole request permitted.
	rjAdmit(t, r.lim, rjA1, 1000, 1000)

	// Tick 7: shaping starts; 50/50 split, A entirely on VLESS (demand).
	res, err := r.tick(7, 25, 25, 0, 50)
	if err != nil || res.Execution.State != g.Applied {
		t.Fatalf("tick 7: %q, %v", res.Execution.State, err)
	}
	if p := res.Observation.Decision.Policy; p == nil || p.Mode != f.Shaped {
		t.Fatalf("tick 7 policy not shaped: %+v", p)
	}
	rjCheckCell(t, res.Execution.Effective, 0, false, 50) // A VLESS
	rjCheckCell(t, res.Execution.Effective, 1, false, 0)  // A WG hard zero
	rjCheckCell(t, res.Execution.Effective, 2, false, 50) // B VLESS

	// No instant credit at the tick itself.
	rjAdmit(t, r.lim, rjA1, 50, 0)
	rjAdmit(t, r.lim, rjB1, 50, 0)
	rjAdmitAll(t, r.lim, rjAW, 1, false)

	// Exactly one simulated second later: A's two VLESS aliases share 50 bytes.
	r.clk.Store(8 * f.TickNS)
	p1, p2 := rjPayload(1, 50), rjPayload(101, 50)
	n1, err1 := r.lim.Admit(rjA1, 50)
	n2, err2 := r.lim.Admit(rjA2, 50)
	if err1 != nil || err2 != nil || n1+n2 != 50 || n1 != 50 {
		t.Fatalf("A admits = %d,%v / %d,%v; want 50 total", n1, err1, n2, err2)
	}
	got := rjTCP(t, p1[:n1], p2[:n2])
	if len(got) != 2 {
		t.Fatalf("got %d connections", len(got))
	}
	if total := rjTotal(got); !bytes.Equal(total, p1[:50]) {
		t.Fatalf("A received %d bytes %v, want exactly the admitted 50", len(total), total)
	}

	// B is independent and gets its own 50.
	pb := rjPayload(201, 50)
	nb, errb := r.lim.Admit(rjB1, 50)
	if errb != nil || nb != 50 {
		t.Fatalf("B admit = %d,%v", nb, errb)
	}
	gotB := rjTCP(t, pb[:nb])
	if total := rjTotal(gotB); !bytes.Equal(total, pb) {
		t.Fatalf("B received %d bytes, want 50 exact", len(total))
	}

	// Tick 8: A offered 50+50 on VLESS, but only A1's 50 was delivered
	// (A2 0, per the actual receivers); B 50. Nothing changes.
	res, err = r.tickOA(8,
		[4]uint64{50, 50, 0, 50},
		[4]uint64{uint64(len(got[0])), uint64(len(got[1])), 0, uint64(len(gotB[0]))})
	if err != nil || res.Execution.State != g.Unchanged {
		t.Fatalf("tick 8: %q, %v; want unchanged", res.Execution.State, err)
	}
	rjCheckCell(t, res.Execution.Effective, 0, false, 50)
	rjCheckCell(t, res.Execution.Effective, 1, false, 0)
	rjCheckCell(t, res.Execution.Effective, 2, false, 50)

	// t9: the real WG bucket is still hard zero and blocks 50.
	r.clk.Store(9 * f.TickNS)
	rjAdmitAll(t, r.lim, rjAW, 50, false)

	// Tick 9: A's whole demand is WG (offered 50) but nothing was achieved
	// because it was blocked; B 50. The switch happens now, from blocked demand.
	res, err = r.tickOA(9,
		[4]uint64{0, 0, 50, 50},
		[4]uint64{0, 0, 0, 50})
	if err != nil || res.Execution.State != g.Applied {
		t.Fatalf("tick 9: %q, %v; want applied", res.Execution.State, err)
	}
	rjCheckCell(t, res.Execution.Effective, 0, false, 0)
	rjCheckCell(t, res.Execution.Effective, 1, false, 50)
	rjCheckCell(t, res.Execution.Effective, 2, false, 50)
	rjAdmit(t, r.lim, rjA1, 50, 0)
	rjAdmitAll(t, r.lim, rjAW, 50, false) // no instant WG credit at the switch

	// t10: WG holds exactly 50; each candidate datagram is sent only if its
	// actual AdmitAll grants it (first granted, second denied).
	r.clk.Store(10 * f.TickNS)
	rjAdmit(t, r.lim, rjA1, 50, 0)

	recv, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("udp listen: %v", err)
	}
	defer recv.Close()
	send, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("udp sender: %v", err)
	}
	defer send.Close()
	cands := [][]byte{rjPayload(33, 50), rjPayload(77, 50)}
	sent := 0
	for i, d := range cands {
		ok, err := r.lim.AdmitAll(rjAW, 50)
		if err != nil {
			t.Fatalf("AdmitAll candidate %d: %v", i, err)
		}
		if ok != (i == 0) {
			t.Fatalf("AdmitAll candidate %d = %v, want %v", i, ok, i == 0)
		}
		if ok {
			if err := send.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatalf("udp write deadline: %v", err)
			}
			if n, err := send.WriteTo(d, recv.LocalAddr()); err != nil || n != len(d) {
				t.Fatalf("udp write = %d,%v", n, err)
			}
			sent++
		}
	}
	if sent != 1 {
		t.Fatalf("sent %d datagrams, want 1", sent)
	}
	buf := make([]byte, 2048)
	if err := recv.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("udp read deadline: %v", err)
	}
	n, _, err := recv.ReadFrom(buf)
	if err != nil || !bytes.Equal(buf[:n], cands[0]) {
		t.Fatalf("udp read = %d,%v; want the exact admitted datagram", n, err)
	}
	// Supplemental only: the denied datagram was never written, so it is quiet.
	if err := recv.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("udp quiet deadline: %v", err)
	}
	if n, _, err := recv.ReadFrom(buf); err == nil {
		t.Fatalf("unexpected extra datagram of %d bytes", n)
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("udp quiet read: %v", err)
	}
}

func TestRateBucketJourneyLostReplyResolvesByInspect(t *testing.T) {
	r := rjNewRig(t)
	r.warm(t)

	// The first write lands in the limiter but its reply is lost.
	r.ex.loseNext = true
	res, err := r.tick(7, 25, 25, 0, 50)
	if !errors.Is(err, g.ErrUnverified) || res.Execution.State != g.Pending || res.Execution.Pending == nil {
		t.Fatalf("tick 7: %q, %v; want pending/unverified", res.Execution.State, err)
	}
	if r.ex.applies != 1 || r.ex.inspects != 0 {
		t.Fatalf("applies=%d inspects=%d, want 1/0", r.ex.applies, r.ex.inspects)
	}

	// Resolve uses read-only Inspect, never a second Apply.
	st, err := r.gov.Resolve(r.ctx)
	if err != nil || st.State != g.Reconciled || st.Pending != nil {
		t.Fatalf("resolve: %q, %v", st.State, err)
	}
	if r.ex.applies != 1 || r.ex.inspects != 1 {
		t.Fatalf("after resolve applies=%d inspects=%d, want 1/1", r.ex.applies, r.ex.inspects)
	}
	rjCheckCell(t, st.Effective, 0, false, 50)

	// No duplicate credit: none at the same instant, then exactly one second's worth.
	rjAdmit(t, r.lim, rjA1, 50, 0)
	r.clk.Store(8 * f.TickNS)
	rjAdmit(t, r.lim, rjA1, 100, 50)
	rjAdmit(t, r.lim, rjA2, 50, 0)

	// An omitted observation writes nothing and preserves the cap.
	res, err = r.gov.Tick(r.ctx, 8*f.TickNS, nil)
	if err != nil || res.Execution.State != g.Held {
		t.Fatalf("omitted tick: %q, %v", res.Execution.State, err)
	}
	if r.ex.applies != 1 {
		t.Fatalf("omitted observation caused %d applies", r.ex.applies)
	}
	r.clk.Store(20 * f.TickNS)
	rjAdmit(t, r.lim, rjA1, 1000, 50) // still capped at its burst
	// The cell that was never written stays unshaped; no cap was invented.
	rjAdmitAll(t, r.lim, rjAW, 1000, true)
}
