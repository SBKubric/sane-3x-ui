package ratewriter

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
	rb "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratebucket"
)

var (
	ruA = f.Alias{Protocol: f.VLESS, Name: "a"}
	ruB = f.Alias{Protocol: f.VLESS, Name: "b"}

	ruSinkErr = errors.New("ru-secret-sink-detail")
)

const ruWait = 5 * time.Second

// ruClock is a controlled monotonic clock; hook runs once inside the next read.
type ruClock struct {
	ns    atomic.Uint64
	calls atomic.Int64
	hook  atomic.Pointer[func()]
}

func (c *ruClock) now() uint64 {
	c.calls.Add(1)
	if h := c.hook.Swap(nil); h != nil {
		(*h)()
	}
	return c.ns.Load()
}
func (c *ruClock) advance(d time.Duration) { c.ns.Add(uint64(d)) }
func (c *ruClock) once(fn func())          { c.hook.Store(&fn) }

// ruSink is a capture buf.Writer that takes real ownership of every buffer.
type ruSink struct {
	mu      sync.Mutex
	calls   [][]byte
	counts  []int
	sizes   []int
	udp     []*xnet.Destination
	failOn  int
	panicOn int
	hook    func(n int)
	sig     chan struct{}
}

func ruNewSink() *ruSink { return &ruSink{sig: make(chan struct{}, 4096)} }

func (s *ruSink) WriteMultiBuffer(mb buf.MultiBuffer) error {
	defer buf.ReleaseMulti(mb)
	s.mu.Lock()
	var data []byte
	var dst *xnet.Destination
	for _, b := range mb {
		if b == nil {
			continue
		}
		data = append(data, b.Bytes()...)
		s.sizes = append(s.sizes, int(b.Len()))
		if dst == nil {
			dst = b.UDP
		}
	}
	s.calls = append(s.calls, data)
	s.counts = append(s.counts, len(mb))
	s.udp = append(s.udp, dst)
	n := len(s.calls)
	hook, fail, pn := s.hook, s.failOn, s.panicOn
	s.mu.Unlock()
	select {
	case s.sig <- struct{}{}:
	default:
	}
	if hook != nil {
		hook(n)
	}
	if pn == n {
		panic("ru: sink panic")
	}
	if fail == n {
		return ruSinkErr
	}
	return nil
}

func (s *ruSink) bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Join(s.calls, nil)
}
func (s *ruSink) n() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.calls) }

// ruEvents records observations; hook runs after recording.
type ruEvents struct {
	mu   sync.Mutex
	list []Event
	hook func(Event)
	sig  chan struct{}
}

func (e *ruEvents) observe(ev Event) {
	e.mu.Lock()
	e.list = append(e.list, ev)
	h := e.hook
	e.mu.Unlock()
	select {
	case e.sig <- struct{}{}:
	default:
	}
	if h != nil {
		h(ev)
	}
}

func (e *ruEvents) all() []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Event(nil), e.list...)
}

func (e *ruEvents) sum() Event {
	var s Event
	for _, ev := range e.all() {
		s.Offered += ev.Offered
		s.Forwarded += ev.Forwarded
		s.Dropped += ev.Dropped
		s.Blocked += ev.Blocked
	}
	return s
}

// ruRig bundles one limiter (alias a and b share a bucket), sink, and events.
type ruRig struct {
	t    *testing.T
	clk  *ruClock
	lim  *rb.Limiter
	sink *ruSink
	ev   *ruEvents
	ctx  context.Context
}

func ruNewLimit(t *testing.T, limit g.Limit, burst uint64) *ruRig {
	t.Helper()
	clk := &ruClock{}
	clk.ns.Store(uint64(time.Second))
	cfg := f.DirectionConfig{
		Scope:       f.Scope{Key: f.Key{Chain: "chain", Direction: f.Down}, Real: "real"},
		CapacityBps: f.Bytes(1 << 30),
		Bindings: []f.Binding{
			{Alias: ruA, Subscription: "S"},
			{Alias: ruB, Subscription: "S"},
		},
	}
	cells := []g.Cell{{Key: g.Key{Subscription: "S", Protocol: f.VLESS}, Limit: limit}}
	lim, err := rb.New(cfg, "gen", cells, burst, clk.now)
	if err != nil {
		t.Fatalf("limiter: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return &ruRig{t: t, clk: clk, lim: lim, sink: ruNewSink(), ev: &ruEvents{sig: make(chan struct{}, 4096)}, ctx: ctx}
}

// ruNew is shaped at 1000 B/s: fund(n) adds exactly n bytes of credit.
func ruNew(t *testing.T, burst uint64) *ruRig {
	return ruNewLimit(t, g.Limit{Bps: f.Bytes(1000)}, burst)
}

func ruNewUnshaped(t *testing.T) *ruRig { return ruNewLimit(t, g.Limit{Unshaped: true}, 1) }

func (r *ruRig) fund(n int) { r.clk.advance(time.Duration(n) * time.Millisecond) }

func (r *ruRig) leftover() uint64 {
	n, err := r.lim.Admit(ruB, 1<<30)
	if err != nil {
		r.t.Fatalf("leftover: %v", err)
	}
	return n
}

func (r *ruRig) writerCtx(ctx context.Context, alias f.Alias, mode Mode) *Writer {
	r.t.Helper()
	w, err := New(ctx, r.sink, r.lim, alias, mode, r.ev.observe)
	if err != nil || w == nil {
		r.t.Fatalf("New: %v", err)
	}
	return w
}

func (r *ruRig) writer(mode Mode) *Writer { r.t.Helper(); return r.writerCtx(r.ctx, ruA, mode) }

func (r *ruRig) waitEv(pred func(Event) bool) {
	r.t.Helper()
	end := time.Now().Add(ruWait)
	for !pred(r.ev.sum()) {
		select {
		case <-r.ev.sig:
		case <-time.After(time.Until(end)):
			r.t.Fatalf("timeout waiting for events: %+v", r.ev.sum())
		}
	}
}

func (r *ruRig) waitBytes(n int) {
	r.t.Helper()
	end := time.Now().Add(ruWait)
	for len(r.sink.bytes()) < n {
		select {
		case <-r.sink.sig:
		case <-time.After(time.Until(end)):
			r.t.Fatalf("timeout waiting for %d sink bytes, have %d", n, len(r.sink.bytes()))
		}
	}
}

func ruPattern(n int, seed byte) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*7) + byte(i>>8) + seed
	}
	return p
}

func ruBuf(t *testing.T, n int, seed byte) *buf.Buffer {
	var b *buf.Buffer
	if n <= buf.Size {
		b = buf.New()
	} else {
		b = buf.NewWithSize(int32(n))
	}
	if _, err := b.Write(ruPattern(n, seed)); err != nil {
		t.Errorf("fill buffer: %v", err)
	}
	return b
}

func ruReleased(b *buf.Buffer) bool { return b.Cap() == 0 }

func ruAllReleased(t *testing.T, bs ...*buf.Buffer) {
	t.Helper()
	for i, b := range bs {
		if b != nil && !ruReleased(b) {
			t.Errorf("buffer %d not released", i)
		}
	}
}

func ruRecv(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(ruWait * 2):
		t.Fatal("timeout waiting for write to return")
		return nil
	}
}

func ruAsync(w *Writer, mb buf.MultiBuffer) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- w.WriteMultiBuffer(mb) }()
	return ch
}

func ruIs(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func ruEq(t *testing.T, got, want Event) {
	t.Helper()
	if got != want {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
}

func TestRateWriterUnitConstructor(t *testing.T) {
	if Stream == 0 || Datagram == 0 || Stream == Datagram {
		t.Fatal("modes must be distinct and nonzero")
	}
	errs := []error{ErrInvalid, ErrBusy, ErrUnavailable, ErrWrite}
	for i := range errs {
		for j := range errs {
			if (i == j) != (errors.Is(errs[i], errs[j])) {
				t.Fatalf("sentinels %d and %d not distinct", i, j)
			}
		}
	}
	r := ruNew(t, 1000)
	var nilCtx context.Context
	canceled, cancel := context.WithTimeout(context.Background(), time.Minute)
	cancel()
	noDeadline, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	var typedNil *ruSink
	cases := []struct {
		name  string
		ctx   context.Context
		next  buf.Writer
		lim   *rb.Limiter
		alias f.Alias
		mode  Mode
	}{
		{"nil ctx", nilCtx, r.sink, r.lim, ruA, Stream},
		{"canceled ctx", canceled, r.sink, r.lim, ruA, Stream},
		{"background no deadline", context.Background(), r.sink, r.lim, ruA, Stream},
		{"cancel-only ctx", noDeadline, r.sink, r.lim, ruA, Datagram},
		{"nil next", r.ctx, nil, r.lim, ruA, Stream},
		{"typed nil next", r.ctx, typedNil, r.lim, ruA, Stream},
		{"nil limiter", r.ctx, r.sink, nil, ruA, Stream},
		{"non-VLESS", r.ctx, r.sink, r.lim, f.Alias{Protocol: f.WG, Name: "a"}, Stream},
		{"empty name", r.ctx, r.sink, r.lim, f.Alias{Protocol: f.VLESS}, Stream},
		{"empty protocol", r.ctx, r.sink, r.lim, f.Alias{Name: "a"}, Stream},
		{"zero mode", r.ctx, r.sink, r.lim, ruA, 0},
	}
	for _, c := range cases {
		w, err := New(c.ctx, c.next, c.lim, c.alias, c.mode, nil)
		if w != nil || !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, %v; want nil, ErrInvalid", c.name, w, err)
		}
	}
	before := r.clk.calls.Load()
	for _, m := range []Mode{Stream, Datagram} {
		w, err := New(r.ctx, r.sink, r.lim, ruA, m, nil)
		if w == nil || err != nil {
			t.Fatalf("valid New(%v): %v", m, err)
		}
	}
	if r.clk.calls.Load() != before || r.sink.n() != 0 {
		t.Fatal("construction must not read the clock or do I/O")
	}
}

func TestRateWriterUnitNilZeroReceiver(t *testing.T) {
	var nilW *Writer
	for name, w := range map[string]*Writer{"nil": nilW, "zero": {}} {
		if err := w.WriteMultiBuffer(nil); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s empty: %v", name, err)
		}
		if err := w.WriteMultiBuffer(buf.MultiBuffer{buf.FromBytes([]byte("x"))}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s data: %v", name, err)
		}
	}
}

func TestRateWriterUnitInvalidBatches(t *testing.T) {
	cases := []struct {
		name string
		mk   func(t *testing.T, m Mode) []*buf.Buffer
	}{
		{"nil slot", func(t *testing.T, m Mode) []*buf.Buffer { return []*buf.Buffer{ruBuf(t, 5, 1), nil, ruBuf(t, 5, 2)} }},
		{"duplicate", func(t *testing.T, m Mode) []*buf.Buffer {
			b := ruBuf(t, 5, 1)
			return []*buf.Buffer{ruBuf(t, 5, 0), b, b}
		}},
		{"empty buffer", func(t *testing.T, m Mode) []*buf.Buffer {
			return []*buf.Buffer{ruBuf(t, 5, 1), buf.New(), ruBuf(t, 5, 2)}
		}},
		{"too many buffers", func(t *testing.T, m Mode) []*buf.Buffer {
			bs := make([]*buf.Buffer, 1025)
			for i := range bs {
				bs[i] = ruBuf(t, 1, byte(i))
			}
			return bs
		}},
		{"over 4MiB", func(t *testing.T, m Mode) []*buf.Buffer {
			bs := []*buf.Buffer{ruBuf(t, 1, 0)}
			for i := 0; i < 4; i++ {
				bs = append(bs, ruBuf(t, 1<<20, byte(i)))
			}
			return bs
		}},
		{"stream metadata", func(t *testing.T, m Mode) []*buf.Buffer {
			b := ruBuf(t, 5, 1)
			if m == Stream {
				d := xnet.UDPDestination(xnet.LocalHostIP, xnet.Port(53))
				b.UDP = &d
			} else {
				b.Clear() // datagram: force the empty-buffer rejection instead
			}
			return []*buf.Buffer{ruBuf(t, 5, 0), b}
		}},
	}
	for _, m := range []Mode{Stream, Datagram} {
		for _, c := range cases {
			r := ruNew(t, 1000)
			r.fund(100)
			w := r.writer(m)
			bs := c.mk(t, m)
			var owned []*buf.Buffer
			seen := map[*buf.Buffer]bool{}
			for _, b := range bs {
				if b != nil && !seen[b] {
					seen[b] = true
					owned = append(owned, b)
				}
			}
			err := w.WriteMultiBuffer(buf.MultiBuffer(bs))
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("%s/%v: err = %v", c.name, m, err)
			}
			ruAllReleased(t, owned...)
			if r.sink.n() != 0 || len(r.ev.all()) != 0 {
				t.Errorf("%s/%v: effects before validation: sink=%d events=%v", c.name, m, r.sink.n(), r.ev.all())
			}
			if got := r.leftover(); got != 100 {
				t.Errorf("%s/%v: debit on invalid input: leftover %d", c.name, m, got)
			}
		}
	}
}

func TestRateWriterUnitEmptyBatch(t *testing.T) {
	for _, m := range []Mode{Stream, Datagram} {
		r := ruNew(t, 1000)
		w := r.writer(m)
		for _, mb := range []buf.MultiBuffer{nil, {}} {
			if err := w.WriteMultiBuffer(mb); err != nil {
				t.Fatalf("empty: %v", err)
			}
		}
		if r.sink.n() != 0 || len(r.ev.all()) != 0 {
			t.Fatal("empty batch must have no effects or events")
		}
	}
}

func TestRateWriterUnitLargeAccepted(t *testing.T) {
	// Exactly 4 MiB in one stream buffer, then 1024 one-byte buffers.
	r := ruNewUnshaped(t)
	w := r.writer(Stream)
	big := ruBuf(t, 4<<20, 3)
	if err := w.WriteMultiBuffer(buf.MultiBuffer{big}); err != nil {
		t.Fatal(err)
	}
	ruAllReleased(t, big)
	if !bytes.Equal(r.sink.bytes(), ruPattern(4<<20, 3)) {
		t.Fatal("4MiB payload mismatch")
	}
	for _, s := range r.sink.sizes {
		if s > buf.Size {
			t.Fatalf("handoff of %d bytes exceeds buf.Size", s)
		}
	}
	mb := make(buf.MultiBuffer, 1024)
	for i := range mb {
		mb[i] = ruBuf(t, 1, byte(i))
	}
	if err := w.WriteMultiBuffer(mb); err != nil {
		t.Fatal(err)
	}
	ruEq(t, r.ev.sum(), Event{Offered: 4<<20 + 1024, Forwarded: 4<<20 + 1024})
	if len(r.sink.bytes()) != 4<<20+1024 {
		t.Fatal("total mismatch")
	}
}

func TestRateWriterUnitStreamLargeShaped(t *testing.T) {
	r := ruNew(t, 100000)
	r.fund(100000)
	w := r.writer(Stream)
	b := ruBuf(t, 20000, 9)
	if err := w.WriteMultiBuffer(buf.MultiBuffer{b}); err != nil {
		t.Fatal(err)
	}
	ruAllReleased(t, b)
	if !bytes.Equal(r.sink.bytes(), ruPattern(20000, 9)) {
		t.Fatal("payload mismatch")
	}
	for _, s := range r.sink.sizes {
		if s > buf.Size {
			t.Fatalf("handoff of %d bytes exceeds buf.Size", s)
		}
	}
	ruEq(t, r.ev.sum(), Event{Offered: 20000, Forwarded: 20000})
	if got := r.leftover(); got != 80000 {
		t.Fatalf("leftover %d, want exactly 80000", got)
	}
}

func TestRateWriterUnitCrossBoundaryAndEvents(t *testing.T) {
	r := ruNew(t, 1000)
	r.fund(50)
	w := r.writer(Stream)
	p1, p2 := ruPattern(30, 1), ruPattern(30, 2)
	b1, b2 := ruBuf(t, 30, 1), ruBuf(t, 30, 2)
	done := ruAsync(w, buf.MultiBuffer{b1, b2})
	r.waitEv(func(e Event) bool { return e.Blocked == 10 })
	r.waitBytes(50)
	if got := r.sink.bytes(); !bytes.Equal(got, append(append([]byte{}, p1...), p2[:20]...)) {
		t.Fatalf("prefix mismatch before credit: %d bytes", len(got))
	}
	select {
	case err := <-done:
		t.Fatalf("returned early: %v", err)
	case <-time.After(60 * time.Millisecond): // several retry ticks pass with no credit
	}
	r.fund(1000)
	if err := ruRecv(t, done); err != nil {
		t.Fatal(err)
	}
	ruAllReleased(t, b1, b2)
	if got := r.sink.bytes(); !bytes.Equal(got, append(append([]byte{}, p1...), p2...)) {
		t.Fatal("exact bytes not retained in order")
	}
	ev := r.ev.all()
	if len(ev) == 0 || ev[0] != (Event{Offered: 60}) {
		t.Fatalf("first event = %+v, want Offered 60 only", ev)
	}
	ruEq(t, r.ev.sum(), Event{Offered: 60, Forwarded: 60, Blocked: 10})
	if got := r.leftover(); got != 990 {
		t.Fatalf("leftover %d, want 990 (debit exactly 60, waits not charged)", got)
	}
}

func TestRateWriterUnitZeroCreditCancel(t *testing.T) {
	r := ruNew(t, 1000)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	w := r.writerCtx(ctx, ruA, Stream)
	b := ruBuf(t, 40, 1)
	done := ruAsync(w, buf.MultiBuffer{b})
	r.waitEv(func(e Event) bool { return e.Blocked == 40 })
	cancel()
	ruIs(t, ruRecv(t, done), context.Canceled)
	ruAllReleased(t, b)
	if r.sink.n() != 0 {
		t.Fatal("sink must not be called")
	}
	ruEq(t, r.ev.sum(), Event{Offered: 40, Blocked: 40})
	r.fund(1000)
	if got := r.leftover(); got != 1000 {
		t.Fatalf("waiting was charged: leftover %d", got)
	}
}

func TestRateWriterUnitZeroCreditDeadline(t *testing.T) {
	r := ruNew(t, 1000)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	w := r.writerCtx(ctx, ruA, Stream)
	b := ruBuf(t, 40, 1)
	start := time.Now()
	ruIs(t, ruRecv(t, ruAsync(w, buf.MultiBuffer{b})), context.DeadlineExceeded)
	if time.Since(start) > 4*time.Second {
		t.Fatal("deadline not honored promptly")
	}
	ruAllReleased(t, b)
	ruEq(t, r.ev.sum(), Event{Offered: 40, Blocked: 40}) // Blocked once across retries
	r.fund(1000)
	if got := r.leftover(); got != 1000 {
		t.Fatalf("waiting was charged: leftover %d", got)
	}
}

func TestRateWriterUnitStreamPartialThenCancel(t *testing.T) {
	r := ruNew(t, 10000)
	r.fund(25)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	w := r.writerCtx(ctx, ruA, Stream)
	b := ruBuf(t, 40, 5)
	done := ruAsync(w, buf.MultiBuffer{b})
	r.waitEv(func(e Event) bool { return e.Blocked == 15 })
	cancel()
	ruIs(t, ruRecv(t, done), context.Canceled)
	ruAllReleased(t, b)
	if !bytes.Equal(r.sink.bytes(), ruPattern(40, 5)[:25]) {
		t.Fatal("delivered prefix mismatch")
	}
	ruEq(t, r.ev.sum(), Event{Offered: 40, Forwarded: 25, Blocked: 15})
	if got := r.leftover(); got != 0 {
		t.Fatalf("leftover %d, want 0", got)
	}
}

func TestRateWriterUnitCancelInsideLimiter(t *testing.T) {
	for _, m := range []Mode{Stream, Datagram} {
		r := ruNew(t, 1000)
		r.fund(100)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		w := r.writerCtx(ctx, ruA, m)
		b := ruBuf(t, 40, 1)
		r.clk.once(cancel)
		err := w.WriteMultiBuffer(buf.MultiBuffer{b})
		cancel()
		ruIs(t, err, context.Canceled)
		ruAllReleased(t, b)
		if r.sink.n() != 0 {
			t.Fatalf("%v: handoff after cancellation", m)
		}
		ruEq(t, r.ev.sum(), Event{Offered: 40})
		if got := r.leftover(); got != 60 {
			t.Fatalf("%v: leftover %d, want 60 (in-flight grant is debited, no refund)", m, got)
		}
	}
}

func TestRateWriterUnitCanceledBeforeWrite(t *testing.T) {
	r := ruNew(t, 1000)
	r.fund(100)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	w := r.writerCtx(ctx, ruA, Stream)
	cancel()
	b := ruBuf(t, 10, 1)
	ruIs(t, w.WriteMultiBuffer(buf.MultiBuffer{b}), context.Canceled)
	ruAllReleased(t, b)
	if r.sink.n() != 0 || len(r.ev.all()) != 0 || r.leftover() != 100 {
		t.Fatal("canceled write must have no effects")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	w2 := r.writerCtx(ctx2, ruA, Datagram)
	<-ctx2.Done()
	b2 := ruBuf(t, 10, 1)
	ruIs(t, w2.WriteMultiBuffer(buf.MultiBuffer{b2}), context.DeadlineExceeded)
	ruAllReleased(t, b2)
	if r.sink.n() != 0 || len(r.ev.all()) != 0 {
		t.Fatal("expired write must have no effects")
	}
}

func TestRateWriterUnitDatagramWholeWithMetadata(t *testing.T) {
	r := ruNew(t, 1000)
	r.fund(1000)
	w := r.writer(Datagram)
	d1 := xnet.UDPDestination(xnet.LocalHostIP, xnet.Port(53))
	d2 := xnet.UDPDestination(xnet.LocalHostIP, xnet.Port(5353))
	b1, b2 := ruBuf(t, 100, 1), ruBuf(t, 600, 2)
	b1.UDP, b2.UDP = &d1, &d2
	if err := w.WriteMultiBuffer(buf.MultiBuffer{b1, b2}); err != nil {
		t.Fatal(err)
	}
	ruAllReleased(t, b1, b2)
	if r.sink.n() != 2 || r.sink.counts[0] != 1 || r.sink.counts[1] != 1 {
		t.Fatalf("each packet must be a separate handoff: %v", r.sink.counts)
	}
	if !bytes.Equal(r.sink.calls[0], ruPattern(100, 1)) || !bytes.Equal(r.sink.calls[1], ruPattern(600, 2)) {
		t.Fatal("datagram bytes changed or split")
	}
	if r.sink.udp[0] != &d1 || r.sink.udp[1] != &d2 {
		t.Fatal("UDP metadata not preserved unchanged")
	}
	ruEq(t, r.ev.sum(), Event{Offered: 700, Forwarded: 700})
	if got := r.leftover(); got != 300 {
		t.Fatalf("leftover %d, want 300", got)
	}
}

func TestRateWriterUnitDatagramDrops(t *testing.T) {
	r := ruNew(t, 100)
	w := r.writer(Datagram)
	// No credit: intentional drop, no waiting, nil error.
	b0 := ruBuf(t, 10, 1)
	start := time.Now()
	if err := w.WriteMultiBuffer(buf.MultiBuffer{b0}); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("datagram must not wait")
	}
	ruAllReleased(t, b0)
	ruEq(t, r.ev.sum(), Event{Offered: 10, Blocked: 10, Dropped: 10})

	// Oversized packet (above burst) is refused whole; a smaller one succeeds.
	r.fund(100)
	big, small := ruBuf(t, 150, 1), ruBuf(t, 40, 2)
	if err := w.WriteMultiBuffer(buf.MultiBuffer{big, small}); err != nil {
		t.Fatal(err)
	}
	ruAllReleased(t, big, small)
	if r.sink.n() != 1 || !bytes.Equal(r.sink.calls[0], ruPattern(40, 2)) {
		t.Fatalf("only the small packet may be forwarded, sink calls %d", r.sink.n())
	}
	later := ruBuf(t, 30, 3)
	if err := w.WriteMultiBuffer(buf.MultiBuffer{later}); err != nil {
		t.Fatal(err)
	}
	if r.sink.n() != 2 || !bytes.Equal(r.sink.calls[1], ruPattern(30, 3)) {
		t.Fatal("subsequent smaller packet must succeed")
	}
	ruEq(t, r.ev.sum(), Event{Offered: 10 + 190 + 30, Forwarded: 70, Blocked: 10 + 150, Dropped: 10 + 150})
	if got := r.leftover(); got != 30 {
		t.Fatalf("leftover %d, want 30 (refused datagrams not debited)", got)
	}
}

func TestRateWriterUnitSinkErrorNoRetryNoRefund(t *testing.T) {
	r := ruNew(t, 1000)
	r.fund(100)
	r.sink.failOn = 2
	w := r.writer(Stream)
	b1, b2, b3 := ruBuf(t, 30, 1), ruBuf(t, 40, 2), ruBuf(t, 50, 3)
	err := w.WriteMultiBuffer(buf.MultiBuffer{b1, b2, b3})
	ruIs(t, err, ErrWrite)
	if errors.Is(err, ruSinkErr) || strings.Contains(err.Error(), "secret") {
		t.Fatal("downstream error detail leaked")
	}
	ruAllReleased(t, b1, b2, b3)
	if r.sink.n() != 2 {
		t.Fatalf("sink calls %d, want 2 (no retry, tail never sent)", r.sink.n())
	}
	ruEq(t, r.ev.sum(), Event{Offered: 120, Forwarded: 30})
	if got := r.leftover(); got != 30 {
		t.Fatalf("leftover %d, want 30 (sent prefix + failed in-flight grant charged, tail not)", got)
	}
}

func TestRateWriterUnitPanicsFailClosed(t *testing.T) {
	// Downstream panic.
	r := ruNew(t, 1000)
	r.fund(100)
	r.sink.panicOn = 1
	w := r.writer(Stream)
	b1, b2 := ruBuf(t, 30, 1), ruBuf(t, 30, 2)
	err := w.WriteMultiBuffer(buf.MultiBuffer{b1, b2})
	ruIs(t, err, ErrWrite)
	if strings.Contains(err.Error(), "panic") {
		t.Fatal("panic value leaked")
	}
	ruAllReleased(t, b1, b2)
	if r.sink.n() != 1 {
		t.Fatal("no retry after panic")
	}
	ruEq(t, r.ev.sum(), Event{Offered: 60})
	if got := r.leftover(); got != 70 {
		t.Fatalf("leftover %d, want 70", got)
	}
	// The writer stays usable afterwards (gate released). leftover drained
	// the credit, so fund exactly what the reuse write needs.
	r.fund(10)
	b3 := ruBuf(t, 10, 3)
	if err := w.WriteMultiBuffer(buf.MultiBuffer{b3}); err != nil {
		t.Fatalf("writer stuck after panic: %v", err)
	}
	ruAllReleased(t, b3)
	if r.sink.n() != 2 || !bytes.Equal(r.sink.bytes()[len(r.sink.bytes())-10:], ruPattern(10, 3)) {
		t.Fatal("reuse write after panic not forwarded intact")
	}

	// Observer panic at Offered: nothing admitted or sent.
	r = ruNew(t, 1000)
	r.fund(100)
	r.ev.hook = func(Event) { panic("ru-panic") }
	w = r.writer(Stream)
	b1, b2 = ruBuf(t, 30, 1), ruBuf(t, 30, 2)
	err = w.WriteMultiBuffer(buf.MultiBuffer{b1, b2})
	ruIs(t, err, ErrUnavailable)
	if strings.Contains(err.Error(), "ru-panic") {
		t.Fatal("panic value leaked")
	}
	ruAllReleased(t, b1, b2)
	if r.sink.n() != 0 || r.leftover() != 100 {
		t.Fatal("observer panic before admission must not send or debit")
	}

	// Observer panic at Forwarded: the second buffer is never sent.
	r = ruNewUnshaped(t)
	r.ev.hook = func(ev Event) {
		if ev.Forwarded > 0 {
			panic("ru-panic")
		}
	}
	w = r.writer(Stream)
	b1, b2 = ruBuf(t, 10, 1), ruBuf(t, 10, 2)
	ruIs(t, w.WriteMultiBuffer(buf.MultiBuffer{b1, b2}), ErrUnavailable)
	ruAllReleased(t, b1, b2)
	if r.sink.n() != 1 {
		t.Fatalf("sink calls %d, want 1", r.sink.n())
	}
}

// ruHoldSink keeps the forwarded buffers without releasing them.
type ruHoldSink struct {
	held []*buf.Buffer
	err  error
}

func (s *ruHoldSink) WriteMultiBuffer(mb buf.MultiBuffer) error {
	s.held = append(s.held, mb...)
	return s.err
}

func TestRateWriterUnitHeldOwnership(t *testing.T) {
	for _, sinkErr := range []error{nil, ruSinkErr} {
		r := ruNew(t, 1000)
		r.fund(100)
		hs := &ruHoldSink{err: sinkErr}
		w, err := New(r.ctx, hs, r.lim, ruA, Stream, r.ev.observe)
		if err != nil || w == nil {
			t.Fatalf("New: %v", err)
		}
		b1, b2 := ruBuf(t, 30, 1), ruBuf(t, 40, 2)
		err = w.WriteMultiBuffer(buf.MultiBuffer{b1, b2})
		if sinkErr == nil {
			if err != nil {
				t.Fatalf("write: %v", err)
			}
		} else {
			ruIs(t, err, ErrWrite)
		}
		want := 2
		if sinkErr != nil {
			want = 1
		}
		if len(hs.held) != want {
			t.Fatalf("sink err %v: held %d buffers, want %d", sinkErr, len(hs.held), want)
		}
		// The sink owns what it received: still intact until it releases it.
		for i, h := range hs.held {
			if ruReleased(h) {
				t.Fatalf("sink err %v: held buffer %d released by writer", sinkErr, i)
			}
		}
		if !bytes.Equal(hs.held[0].Bytes(), ruPattern(30, 1)) {
			t.Fatalf("sink err %v: held buffer corrupted", sinkErr)
		}
		if sinkErr == nil && !bytes.Equal(hs.held[1].Bytes(), ruPattern(40, 2)) {
			t.Fatal("second held buffer corrupted")
		}
		if sinkErr != nil {
			// The unforwarded tail is the writer's to release.
			ruAllReleased(t, b2)
		}
		for _, h := range hs.held {
			h.Release()
		}
		ruAllReleased(t, b1, b2)
	}
}

func TestRateWriterUnitLimiterFailuresUnavailable(t *testing.T) {
	for _, m := range []Mode{Stream, Datagram} {
		r := ruNew(t, 1000)
		r.fund(100)
		w, err := New(r.ctx, r.sink, &rb.Limiter{}, ruA, m, r.ev.observe)
		if err != nil || w == nil {
			t.Fatalf("zero limiter/%v: New: %v", m, err)
		}
		b := ruBuf(t, 20, 1)
		err = w.WriteMultiBuffer(buf.MultiBuffer{b})
		if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) {
			t.Errorf("zero limiter/%v: err = %v, want only ErrUnavailable", m, err)
		}
		ruAllReleased(t, b)
		if r.sink.n() != 0 {
			t.Errorf("zero limiter/%v: sink called", m)
		}
		ruEq(t, r.ev.sum(), Event{Offered: 20})
	}
	for _, m := range []Mode{Stream, Datagram} {
		for _, name := range []string{"unknown alias", "clock failure"} {
			r := ruNew(t, 1000)
			r.fund(100)
			alias := ruA
			if name == "unknown alias" {
				alias = f.Alias{Protocol: f.VLESS, Name: "zz"}
			} else {
				r.clk.ns.Store(0) // non-monotonic trusted clock
			}
			w := r.writerCtx(r.ctx, alias, m)
			b := ruBuf(t, 20, 1)
			err := w.WriteMultiBuffer(buf.MultiBuffer{b})
			if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) {
				t.Errorf("%s/%v: err = %v, want only ErrUnavailable", name, m, err)
			}
			ruAllReleased(t, b)
			if r.sink.n() != 0 {
				t.Errorf("%s/%v: sink called", name, m)
			}
			ruEq(t, r.ev.sum(), Event{Offered: 20})
		}
	}
}

func TestRateWriterUnitBusyReentrantAndConcurrent(t *testing.T) {
	r := ruNewUnshaped(t)
	var w *Writer
	entered, gate := make(chan struct{}), make(chan struct{})
	var reErr error
	var inner *buf.Buffer
	r.sink.hook = func(int) {
		inner = ruBuf(t, 3, 1)
		reErr = w.WriteMultiBuffer(buf.MultiBuffer{inner}) // reentrant from downstream
		close(entered)
		select {
		case <-gate:
		case <-time.After(ruWait):
		}
	}
	w = r.writer(Stream)
	first := ruBuf(t, 10, 1)
	done := ruAsync(w, buf.MultiBuffer{first})
	select {
	case <-entered:
	case <-time.After(ruWait):
		t.Fatal("sink not entered")
	}
	ruIs(t, reErr, ErrBusy)
	ruAllReleased(t, inner)
	second := ruBuf(t, 4, 2)
	ruIs(t, w.WriteMultiBuffer(buf.MultiBuffer{second}), ErrBusy)
	ruAllReleased(t, second)
	// A separate writer on the same limiter is unaffected.
	other, err := New(r.ctx, ruNewSink(), r.lim, ruB, Datagram, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.WriteMultiBuffer(buf.MultiBuffer{ruBuf(t, 2, 1)}); err != nil {
		t.Fatalf("independent writer: %v", err)
	}
	close(gate)
	if err := ruRecv(t, done); err != nil {
		t.Fatal(err)
	}
	ruEq(t, r.ev.sum(), Event{Offered: 10, Forwarded: 10}) // busy attempts record nothing
	if r.sink.n() != 1 {
		t.Fatal("busy attempts must not reach the sink")
	}

	// Reentrant call from the observer.
	r2 := ruNewUnshaped(t)
	var w2 *Writer
	var obsErr error
	var obsBuf *buf.Buffer
	var once sync.Once
	r2.ev.hook = func(Event) {
		once.Do(func() {
			obsBuf = ruBuf(t, 3, 1)
			obsErr = w2.WriteMultiBuffer(buf.MultiBuffer{obsBuf})
		})
	}
	w2 = r2.writer(Stream)
	if err := w2.WriteMultiBuffer(buf.MultiBuffer{ruBuf(t, 10, 1)}); err != nil {
		t.Fatal(err)
	}
	ruIs(t, obsErr, ErrBusy)
	ruAllReleased(t, obsBuf)
	ruEq(t, r2.ev.sum(), Event{Offered: 10, Forwarded: 10})
}

func TestRateWriterUnitIndependentWritersRace(t *testing.T) {
	r := ruNewUnshaped(t)
	const writers, rounds = 4, 25
	sinks := make([]*ruSink, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		sinks[i] = ruNewSink()
		mode := Stream
		if i%2 == 1 {
			mode = Datagram
		}
		alias := ruA
		if i >= 2 {
			alias = ruB
		}
		w, err := New(r.ctx, sinks[i], r.lim, alias, mode, nil)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < rounds; j++ {
				if err := w.WriteMultiBuffer(buf.MultiBuffer{ruBuf(t, 10, 1)}); err != nil {
					t.Errorf("write: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	for i, s := range sinks {
		if len(s.bytes()) != 10*rounds {
			t.Errorf("writer %d delivered %d bytes", i, len(s.bytes()))
		}
	}
}
