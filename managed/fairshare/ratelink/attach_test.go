package ratelink

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/common/uuid"
	"github.com/xtls/xray-core/proxy/vless"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
	rb "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratebucket"
	rw "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratewriter"
)

// These journeys exercise Attach only. They do not claim that any dispatcher
// or authenticator is installed: the inbound session is synthetic and stands
// in for an already-authenticated one.

const jlnWait = 5 * time.Second

var (
	jlnA1    = f.Alias{Protocol: f.VLESS, Name: "a1"}
	jlnA2    = f.Alias{Protocol: f.VLESS, Name: "a2"}
	jlnID    = uuid.UUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	jlnOther = uuid.UUID{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
)

// jlnClock is a controlled clock that counts reads.
type jlnClock struct{ v, reads atomic.Uint64 }

func (c *jlnClock) now() uint64 { c.reads.Add(1); return c.v.Load() }

type jlnEnv struct {
	clk      *jlnClock
	up, down *rb.Limiter
}

func jlnLimiter(t *testing.T, clk *jlnClock, dir f.Direction, gen string) *rb.Limiter {
	t.Helper()
	cfg := f.DirectionConfig{
		Scope:       f.Scope{Key: f.Key{Chain: "jln-chain", Direction: dir}, Real: "jln-real"},
		CapacityBps: f.Bytes(100),
		Bindings: []f.Binding{
			{Alias: jlnA1, Subscription: "A"},
			{Alias: jlnA2, Subscription: "A"},
		},
	}
	initial := []g.Cell{{Key: g.Key{Subscription: "A", Protocol: f.VLESS}, Limit: g.Limit{Bps: f.Bytes(50)}}}
	lim, err := rb.New(cfg, gen, initial, 50, clk.now)
	if err != nil {
		t.Fatalf("ratebucket.New: %v", err)
	}
	return lim
}

func jlnNewEnv(t *testing.T) *jlnEnv {
	clk := &jlnClock{}
	return &jlnEnv{clk: clk, up: jlnLimiter(t, clk, f.Up, "gen"), down: jlnLimiter(t, clk, f.Down, "gen")}
}

// jlnRec records events and signals on Blocked.
type jlnRec struct {
	mu   sync.Mutex
	tot  rw.Event
	sig  chan struct{}
	call atomic.Int32
}

func jlnNewRec() *jlnRec { return &jlnRec{sig: make(chan struct{}, 64)} }

func (r *jlnRec) observe(e rw.Event) {
	r.call.Add(1)
	r.mu.Lock()
	r.tot.Offered += e.Offered
	r.tot.Forwarded += e.Forwarded
	r.tot.Dropped += e.Dropped
	r.tot.Blocked += e.Blocked
	r.mu.Unlock()
	if e.Blocked > 0 {
		select {
		case r.sig <- struct{}{}:
		default:
		}
	}
}

func (r *jlnRec) total() rw.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tot
}

func (r *jlnRec) waitBlocked(t *testing.T) {
	t.Helper()
	select {
	case <-r.sig:
	case <-time.After(jlnWait):
		t.Fatal("timed out waiting for blocked event")
	}
}

// jlnSrc counts reads of the wrapped reader.
type jlnSrc struct {
	r     buf.Reader
	reads atomic.Int32
}

func (s *jlnSrc) ReadMultiBuffer() (buf.MultiBuffer, error) {
	s.reads.Add(1)
	return s.r.ReadMultiBuffer()
}

// jlnScript returns scripted batches, then io.EOF.
type jlnScript struct{ batches []buf.MultiBuffer }

func (s *jlnScript) ReadMultiBuffer() (buf.MultiBuffer, error) {
	if len(s.batches) == 0 {
		return nil, io.EOF
	}
	mb := s.batches[0]
	s.batches = s.batches[1:]
	return mb, nil
}

// jlnDst records each written buffer (bytes and UDP destination) and releases it.
type jlnDst struct {
	mu     sync.Mutex
	data   [][]byte
	udp    []*xnet.Destination
	writes atomic.Int32
}

func (d *jlnDst) WriteMultiBuffer(mb buf.MultiBuffer) error {
	d.writes.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, b := range mb {
		d.data = append(d.data, append([]byte(nil), b.Bytes()...))
		d.udp = append(d.udp, b.UDP)
	}
	buf.ReleaseMulti(mb)
	return nil
}

// jlnSink is the io.Writer behind a real buf.NewWriter.
type jlnSink struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *jlnSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *jlnSink) bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.b.Bytes()...)
}

// jlnAcct is a non-VLESS account type.
type jlnAcct struct{}

func (jlnAcct) Equals(protocol.Account) bool { return false }
func (jlnAcct) ToProto() proto.Message       { return nil }

type jlnFix struct {
	env      *jlnEnv
	base     context.Context
	in       *session.Inbound
	acct     *vless.MemoryAccount
	b        Binding
	cmd      protocol.RequestCommand
	raw      *jlnSrc
	src      buf.Reader
	dst      buf.Writer
	sink     *jlnSink
	upRec    *jlnRec
	downRec  *jlnRec
	upObs    rw.Observe
	downObs  rw.Observe
	ctxOther context.Context // replaces the derived context when set
}

func jlnNewFix(t *testing.T, env *jlnEnv, alias f.Alias, payload []byte) *jlnFix {
	t.Helper()
	base, cancel := context.WithTimeout(context.Background(), 2*jlnWait)
	t.Cleanup(cancel)
	acct := &vless.MemoryAccount{ID: protocol.NewID(jlnID)}
	x := &jlnFix{
		env:  env,
		base: base,
		acct: acct,
		in: &session.Inbound{
			Name: "vless", Tag: "jln-in", CanSpliceCopy: 3,
			User: &protocol.MemoryUser{Email: "jln-user", Account: acct},
		},
		b: Binding{
			Chain: "jln-chain", Real: "jln-real", Generation: "gen", Tag: "jln-in", Email: "jln-user", ID: jlnID,
			User: f.Binding{Alias: alias, Subscription: "A"}, Up: env.up, Down: env.down,
		},
		cmd:     protocol.RequestCommandTCP,
		raw:     &jlnSrc{r: buf.NewReader(bytes.NewReader(payload))},
		sink:    &jlnSink{},
		upRec:   jlnNewRec(),
		downRec: jlnNewRec(),
	}
	x.src = x.raw
	x.dst = buf.NewWriter(x.sink)
	x.upObs, x.downObs = x.upRec.observe, x.downRec.observe
	return x
}

func (x *jlnFix) attach() (*Link, error) {
	ctx := x.base
	if x.ctxOther != nil {
		ctx = x.ctxOther
	}
	if x.in != nil {
		ctx = session.ContextWithInbound(ctx, x.in)
	}
	return Attach(ctx, x.b, x.cmd, x.src, x.dst, x.upObs, x.downObs)
}

func (x *jlnFix) mustAttach(t *testing.T) *Link {
	t.Helper()
	l, err := x.attach()
	if err != nil || l == nil {
		t.Fatalf("Attach = %v, %v", l, err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func jlnPayload(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*7 + 3)
	}
	return p
}

func jlnBuf(t *testing.T, p []byte) *buf.Buffer {
	t.Helper()
	b := buf.New()
	if _, err := b.Write(p); err != nil {
		t.Fatalf("buffer write: %v", err)
	}
	return b
}

type jlnRes struct {
	mb  buf.MultiBuffer
	err error
}

func jlnAsyncRead(r buf.Reader) <-chan jlnRes {
	ch := make(chan jlnRes, 1)
	go func() { mb, err := r.ReadMultiBuffer(); ch <- jlnRes{mb, err} }()
	return ch
}

func jlnAsyncWrite(t *testing.T, w buf.Writer, p []byte) <-chan error {
	ch := make(chan error, 1)
	mb := buf.MultiBuffer{jlnBuf(t, p)}
	go func() { ch <- w.WriteMultiBuffer(mb) }()
	return ch
}

func jlnGot(t *testing.T, ch <-chan jlnRes) jlnRes {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(jlnWait):
		t.Fatal("read did not return")
		return jlnRes{}
	}
}

func jlnPending[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s returned early", what)
	default:
	}
}

// jlnRead reads one buffer synchronously and returns its bytes.
func jlnRead(t *testing.T, r buf.Reader) []byte {
	t.Helper()
	res := jlnGot(t, jlnAsyncRead(r))
	if res.err != nil {
		t.Fatalf("read: %v", res.err)
	}
	if len(res.mb) != 1 || res.mb[0] == nil {
		t.Fatalf("read = %d bufs, want exactly one non-nil buffer", len(res.mb))
	}
	p := append([]byte(nil), res.mb[0].Bytes()...)
	buf.ReleaseMulti(res.mb)
	return p
}

func TestRateLinkAttachRejectsBeforeSideEffects(t *testing.T) {
	var nilSrc *jlnSrc
	var nilDst *jlnDst
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	unbounded, cancelU := context.WithCancel(context.Background())
	defer cancelU()

	cases := []struct {
		name string
		mut  func(x *jlnFix)
	}{
		{"wrong id", func(x *jlnFix) { x.acct.ID = protocol.NewID(jlnOther) }},
		{"zero id", func(x *jlnFix) { x.b.ID = uuid.UUID{}; x.acct.ID = protocol.NewID(uuid.UUID{}) }},
		{"nil account id", func(x *jlnFix) { x.acct.ID = nil }},
		{"wrong tag", func(x *jlnFix) { x.in.Tag = "other" }},
		{"empty tag", func(x *jlnFix) { x.b.Tag, x.in.Tag = "", "" }},
		{"padded tag", func(x *jlnFix) { x.b.Tag, x.in.Tag = " jln-in ", " jln-in " }},
		{"wrong email", func(x *jlnFix) { x.in.User.Email = "other" }},
		{"empty email", func(x *jlnFix) { x.b.Email, x.in.User.Email = "", "" }},
		{"padded email", func(x *jlnFix) { x.b.Email, x.in.User.Email = "jln-user ", "jln-user " }},
		{"wrong inbound type", func(x *jlnFix) { x.in.Name = "trojan" }},
		{"no inbound", func(x *jlnFix) { x.in = nil }},
		{"nil user", func(x *jlnFix) { x.in.User = nil }},
		{"nil account", func(x *jlnFix) { x.in.User.Account = nil }},
		{"typed nil account", func(x *jlnFix) { x.in.User.Account = (*vless.MemoryAccount)(nil) }},
		{"foreign account", func(x *jlnFix) { x.in.User.Account = jlnAcct{} }},
		{"reverse account", func(x *jlnFix) { x.acct.Reverse = &vless.Reverse{} }},
		{"vision flow", func(x *jlnFix) { x.acct.Flow = "xtls-rprx-vision" }},
		{"splice 1", func(x *jlnFix) { x.in.CanSpliceCopy = 1 }},
		{"splice 2", func(x *jlnFix) { x.in.CanSpliceCopy = 2 }},
		{"mux", func(x *jlnFix) { x.cmd = protocol.RequestCommandMux }},
		{"reverse cmd", func(x *jlnFix) { x.cmd = protocol.RequestCommandRvs }},
		{"unknown cmd", func(x *jlnFix) { x.cmd = protocol.RequestCommand(9) }},
		{"swapped direction", func(x *jlnFix) { x.b.Up, x.b.Down = x.b.Down, x.b.Up }},
		{"stale generation limiter", func(x *jlnFix) { x.b.Up = jlnLimiter(t, x.env.clk, f.Up, "old") }},
		{"wrong chain", func(x *jlnFix) { x.b.Chain = "other" }},
		{"wrong real", func(x *jlnFix) { x.b.Real = "other" }},
		{"wrong generation", func(x *jlnFix) { x.b.Generation = "other" }},
		{"empty chain", func(x *jlnFix) { x.b.Chain = "" }},
		{"empty real", func(x *jlnFix) { x.b.Real = "" }},
		{"empty generation", func(x *jlnFix) { x.b.Generation = "" }},
		{"unknown alias", func(x *jlnFix) { x.b.User.Alias.Name = "zz" }},
		{"padded alias", func(x *jlnFix) { x.b.User.Alias.Name = " a1" }},
		{"wrong protocol", func(x *jlnFix) { x.b.User.Alias.Protocol = f.WG }},
		{"wrong subscription", func(x *jlnFix) { x.b.User.Subscription = "B" }},
		{"technical user", func(x *jlnFix) { x.b.User.Technical = true }},
		{"nil up", func(x *jlnFix) { x.b.Up = nil }},
		{"zero down", func(x *jlnFix) { x.b.Down = &rb.Limiter{} }},
		{"nil src", func(x *jlnFix) { x.src = nil }},
		{"typed nil src", func(x *jlnFix) { x.src = nilSrc }},
		{"nil dst", func(x *jlnFix) { x.dst = nil }},
		{"typed nil dst", func(x *jlnFix) { x.dst = nilDst }},
		{"canceled ctx", func(x *jlnFix) { x.ctxOther = cancelled }},
		{"unbounded ctx", func(x *jlnFix) { x.ctxOther = unbounded }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := jlnNewEnv(t)
			x := jlnNewFix(t, env, jlnA1, jlnPayload(10))
			dst := &jlnDst{}
			if tc.name != "nil dst" && tc.name != "typed nil dst" {
				x.dst = dst
			}
			tc.mut(x)
			before := env.clk.reads.Load()
			l, err := x.attach()
			if l != nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("Attach = %v, %v; want nil, ErrInvalid", l, err)
			}
			if x.raw.reads.Load() != 0 || dst.writes.Load() != 0 ||
				x.upRec.call.Load() != 0 || x.downRec.call.Load() != 0 ||
				env.clk.reads.Load() != before {
				t.Fatal("rejected Attach had a side effect")
			}
		})
	}
}

// TestRateLinkAttachSharedBudgetControl is the negative control: 100 uplink
// bytes against 50 credit must deliver only 50 until the controlled refill,
// another alias of the subscription cannot spend either budget, and up and
// down are independent.
func TestRateLinkAttachSharedBudgetControl(t *testing.T) {
	env := jlnNewEnv(t)
	payload := jlnPayload(100)
	x1 := jlnNewFix(t, env, jlnA1, payload)
	x2 := jlnNewFix(t, env, jlnA2, jlnPayload(10))
	l1, l2 := x1.mustAttach(t), x2.mustAttach(t)

	env.clk.v.Store(f.TickNS)
	if got := jlnRead(t, l1.Reader); !bytes.Equal(got, payload[:50]) {
		t.Fatalf("first uplink read = %d bytes, want exact first 50", len(got))
	}
	down := jlnPayload(100)
	if err := l1.Writer.WriteMultiBuffer(buf.MultiBuffer{jlnBuf(t, down[:50])}); err != nil {
		t.Fatalf("down write: %v", err)
	}

	r1 := jlnAsyncRead(l1.Reader)
	r2 := jlnAsyncRead(l2.Reader)
	w2 := jlnAsyncWrite(t, l2.Writer, jlnPayload(10))
	x1.upRec.waitBlocked(t)
	x2.upRec.waitBlocked(t)
	x2.downRec.waitBlocked(t)
	jlnPending(t, r1, "uplink 1")
	jlnPending(t, r2, "uplink 2")
	jlnPending(t, w2, "downlink 2")
	if len(x2.sink.bytes()) != 0 || x2.upRec.total().Forwarded != 0 || x2.downRec.total().Forwarded != 0 {
		t.Fatal("second alias consumed budget before replenishment")
	}
	if got := x1.upRec.total().Forwarded; got != 50 {
		t.Fatalf("uplink forwarded %d before refill, want 50", got)
	}

	// Closing link 2 must end its waits without admission.
	if err := l2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if res := jlnGot(t, r2); !errors.Is(res.err, context.Canceled) || len(res.mb) != 0 {
		t.Fatalf("closed read = %d bufs, %v; want canceled", len(res.mb), res.err)
	}
	select {
	case err := <-w2:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("closed write = %v, want canceled", err)
		}
	case <-time.After(jlnWait):
		t.Fatal("closed write did not return")
	}

	env.clk.v.Store(2 * f.TickNS)
	res := jlnGot(t, r1)
	if res.err != nil || len(res.mb) != 1 || res.mb[0] == nil {
		t.Fatalf("second uplink read = %d bufs, %v; want one non-nil buffer", len(res.mb), res.err)
	}
	if !bytes.Equal(res.mb[0].Bytes(), payload[50:]) {
		t.Fatalf("second uplink read = %d bytes, want exact remaining 50", res.mb.Len())
	}
	buf.ReleaseMulti(res.mb)
	if err := l1.Writer.WriteMultiBuffer(buf.MultiBuffer{jlnBuf(t, down[50:])}); err != nil {
		t.Fatalf("second down write: %v", err)
	}
	if end := jlnGot(t, jlnAsyncRead(l1.Reader)); end.err != io.EOF || len(end.mb) != 0 {
		t.Fatalf("final read = %d bufs, %v; want exact EOF", len(end.mb), end.err)
	}
	if got := x1.sink.bytes(); !bytes.Equal(got, down) {
		t.Fatalf("downlink delivered %d bytes, want exact 100", len(got))
	}
	if got, want := x1.upRec.total(), (rw.Event{Offered: 100, Forwarded: 100, Blocked: 50}); got != want {
		t.Fatalf("uplink events %+v, want %+v", got, want)
	}
	if len(x2.sink.bytes()) != 0 {
		t.Fatal("closed link delivered downlink bytes")
	}
}

func TestRateLinkAttachKeepsPrivateHandles(t *testing.T) {
	env := jlnNewEnv(t)
	x := jlnNewFix(t, env, jlnA1, jlnPayload(100))
	l := x.mustAttach(t)

	// Redirecting the caller's handles after Attach must not change the link.
	spare := jlnLimiter(t, env.clk, f.Up, "gen")
	x.b.Up, x.b.Down = spare, nil

	env.clk.v.Store(f.TickNS)
	if got := jlnRead(t, l.Reader); len(got) != 50 {
		t.Fatalf("read %d bytes, want the original limiter's 50", len(got))
	}
	if n, err := spare.Admit(jlnA1, 50); err != nil || n != 50 {
		t.Fatalf("spare Admit = %d, %v; want untouched 50", n, err)
	}
	if err := l.Writer.WriteMultiBuffer(buf.MultiBuffer{jlnBuf(t, jlnPayload(50))}); err != nil {
		t.Fatalf("down write: %v", err)
	}
	if n, err := env.down.Admit(jlnA1, 1); err != nil || n != 0 {
		t.Fatalf("original down Admit = %d, %v; want spent", n, err)
	}
}

func TestRateLinkAttachUDPWhole(t *testing.T) {
	env := jlnNewEnv(t)
	x := jlnNewFix(t, env, jlnA1, nil)
	x.cmd = protocol.RequestCommandUDP
	dest := &xnet.Destination{Port: 53}
	d1, d2, d3 := jlnPayload(40), jlnPayload(60), jlnPayload(10)
	mk := func(p []byte) *buf.Buffer { b := jlnBuf(t, p); b.UDP = dest; return b }
	x.src = &jlnScript{batches: []buf.MultiBuffer{{mk(d1), mk(d2), mk(d3)}}}
	dst := &jlnDst{}
	x.dst = dst
	l := x.mustAttach(t)

	env.clk.v.Store(f.TickNS)
	for i, want := range [][]byte{d1, d3} { // d2 is dropped whole
		res := jlnGot(t, jlnAsyncRead(l.Reader))
		if res.err != nil || len(res.mb) != 1 || !bytes.Equal(res.mb[0].Bytes(), want) || res.mb[0].UDP != dest {
			t.Fatalf("datagram %d wrong: %d bufs, %v", i, len(res.mb), res.err)
		}
		buf.ReleaseMulti(res.mb)
	}
	if end := jlnGot(t, jlnAsyncRead(l.Reader)); end.err != io.EOF {
		t.Fatalf("end = %v, want EOF", end.err)
	}
	if got, want := x.upRec.total(), (rw.Event{Offered: 110, Forwarded: 50, Blocked: 60, Dropped: 60}); got != want {
		t.Fatalf("uplink events %+v, want %+v", got, want)
	}

	out := jlnBuf(t, jlnPayload(50))
	out.UDP = dest
	if err := l.Writer.WriteMultiBuffer(buf.MultiBuffer{out}); err != nil {
		t.Fatalf("datagram write: %v", err)
	}
	if len(dst.data) != 1 || !bytes.Equal(dst.data[0], jlnPayload(50)) || dst.udp[0] != dest {
		t.Fatal("downlink datagram not forwarded whole with metadata")
	}
}

func TestRateLinkAttachCloseWhileBlocked(t *testing.T) {
	env := jlnNewEnv(t)
	x := jlnNewFix(t, env, jlnA1, jlnPayload(100))
	l := x.mustAttach(t)

	env.clk.v.Store(f.TickNS)
	_ = jlnRead(t, l.Reader)
	pending := jlnAsyncRead(l.Reader)
	x.upRec.waitBlocked(t)

	cp := *l // copies share one lifecycle
	var wg sync.WaitGroup
	for _, c := range []*Link{l, &cp} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = c.Close() }()
	}
	wg.Wait()
	if res := jlnGot(t, pending); !errors.Is(res.err, context.Canceled) || len(res.mb) != 0 {
		t.Fatalf("blocked read = %d bufs, %v; want canceled", len(res.mb), res.err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("repeat Close: %v", err)
	}
	var nilLink *Link
	if err := nilLink.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}

	// No more admission even with ample credit.
	env.clk.v.Store(10 * f.TickNS)
	if res := jlnGot(t, jlnAsyncRead(l.Reader)); res.err == nil || len(res.mb) != 0 {
		t.Fatalf("read after Close = %d bufs, %v; want failure", len(res.mb), res.err)
	}
	if err := l.Writer.WriteMultiBuffer(buf.MultiBuffer{jlnBuf(t, jlnPayload(10))}); err == nil {
		t.Fatal("write after Close succeeded")
	}
	if len(x.sink.bytes()) != 0 || x.raw.reads.Load() != 1 {
		t.Fatalf("admission after Close: sink=%d reads=%d", len(x.sink.bytes()), x.raw.reads.Load())
	}
	if got := x.upRec.total().Forwarded; got != 50 {
		t.Fatalf("uplink forwarded %d, want only the first 50", got)
	}
}
