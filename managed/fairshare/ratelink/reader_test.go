package ratelink

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	rw "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratewriter"
)

var (
	ruplA      = f.Alias{Protocol: f.VLESS, Name: "a"}
	ruplOpen   = g.Limit{Unshaped: true, Bps: f.Bytes(0)}
	ruplSlow   = g.Limit{Bps: f.Bytes(1000)} // 1 ms of clock == 1 byte of credit
	ruplSecret = errors.New("rupl-secret-source-detail")
)

// ruplClock is a controlled monotonic clock.
type ruplClock struct{ ns atomic.Uint64 }

func (c *ruplClock) now() uint64 { return c.ns.Load() }
func (c *ruplClock) fund(n int)  { c.ns.Add(uint64(n) * uint64(time.Millisecond)) }

type ruplStep struct {
	mb   buf.MultiBuffer
	err  error
	fn   func()
	boom bool
}

// ruplSrc is a synthetic buf.Reader that counts calls; at the end it yields
// loop() buffers if set, else io.EOF.
type ruplSrc struct {
	mu    sync.Mutex
	steps []ruplStep
	calls atomic.Int64
	loop  func() buf.MultiBuffer
}

func (s *ruplSrc) ReadMultiBuffer() (buf.MultiBuffer, error) {
	s.calls.Add(1)
	s.mu.Lock()
	if len(s.steps) == 0 {
		loop := s.loop
		s.mu.Unlock()
		if loop != nil {
			return loop(), nil
		}
		return nil, io.EOF
	}
	st := s.steps[0]
	s.steps = s.steps[1:]
	s.mu.Unlock()
	if st.fn != nil {
		st.fn()
	}
	if st.boom {
		panic("rupl: source")
	}
	return st.mb, st.err
}

type ruplEvents struct {
	mu   sync.Mutex
	list []rw.Event
	hook func(rw.Event)
}

func (e *ruplEvents) observe(ev rw.Event) {
	e.mu.Lock()
	e.list = append(e.list, ev)
	h := e.hook
	e.mu.Unlock()
	if h != nil {
		h(ev)
	}
}

func (e *ruplEvents) sum() (s rw.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.list {
		s.Offered += ev.Offered
		s.Forwarded += ev.Forwarded
		s.Dropped += ev.Dropped
		s.Blocked += ev.Blocked
	}
	return s
}

func (e *ruplEvents) count(pred func(rw.Event) bool) (n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.list {
		if pred(ev) {
			n++
		}
	}
	return n
}

func (e *ruplEvents) wait(t *testing.T, pred func(rw.Event) bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if e.count(pred) > 0 {
			return
		}
	}
	t.Fatal("rupl: event not observed")
}

func ruplBlocked(e rw.Event) bool   { return e.Blocked > 0 }
func ruplOffered(e rw.Event) bool   { return e.Offered > 0 }
func ruplForwarded(e rw.Event) bool { return e.Forwarded > 0 }

type ruplRig struct {
	t   *testing.T
	clk *ruplClock
	ctx context.Context
	src *ruplSrc
	ev  *ruplEvents
	lim *rb.Limiter
}

func ruplNew(t *testing.T, limit g.Limit, burst uint64) *ruplRig {
	t.Helper()
	clk := &ruplClock{}
	clk.ns.Store(uint64(time.Second))
	cfg := f.DirectionConfig{
		Scope:       f.Scope{Key: f.Key{Chain: "chain", Direction: f.Up}, Real: "real"},
		CapacityBps: f.Bytes(1 << 30),
		Bindings:    []f.Binding{{Alias: ruplA, Subscription: "S"}},
	}
	cells := []g.Cell{{Key: g.Key{Subscription: "S", Protocol: f.VLESS}, Limit: limit}}
	lim, err := rb.New(cfg, "gen", cells, burst, clk.now)
	if err != nil {
		t.Fatalf("limiter: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return &ruplRig{t: t, clk: clk, ctx: ctx, src: &ruplSrc{}, ev: &ruplEvents{}, lim: lim}
}

func (r *ruplRig) readerCtx(ctx context.Context, mode rw.Mode) *reader {
	rd := newReader(ctx, r.src, r.lim, ruplA, mode, r.ev.observe)
	r.t.Cleanup(rd.stop)
	return rd
}

func (r *ruplRig) reader(mode rw.Mode) *reader { return r.readerCtx(r.ctx, mode) }

func ruplBuf(n int, seed byte) *buf.Buffer {
	b := buf.New()
	p := make([]byte, n)
	for i := range p {
		p[i] = seed + byte(i)
	}
	if _, err := b.Write(p); err != nil {
		panic(err)
	}
	return b
}

func ruplDgram(n int) *buf.Buffer {
	b := ruplBuf(n, 1)
	d := xnet.UDPDestination(xnet.LocalHostIP, xnet.Port(53))
	b.UDP = &d
	return b
}

// ruplOne performs one read, checking the one-buffer-per-read contract.
func ruplOne(t *testing.T, rd *reader) (*buf.Buffer, error) {
	t.Helper()
	mb, err := rd.ReadMultiBuffer()
	if err != nil {
		if mb != nil {
			t.Fatal("rupl: buffers returned with error")
		}
		return nil, err
	}
	if len(mb) != 1 || mb[0] == nil || mb[0].Len() <= 0 {
		t.Fatalf("rupl: want one non-empty buffer, got %d", len(mb))
	}
	return mb[0], nil
}

// ruplDrain reads until error, releasing and collecting every transfer.
func ruplDrain(t *testing.T, rd *reader) ([]byte, error) {
	t.Helper()
	var got []byte
	for {
		b, err := ruplOne(t, rd)
		if err != nil {
			return got, err
		}
		got = append(got, b.Bytes()...)
		b.Release()
	}
}

type ruplRes struct {
	mb  buf.MultiBuffer
	err error
}

func ruplGo(rd *reader) <-chan ruplRes {
	ch := make(chan ruplRes, 1)
	go func() {
		mb, err := rd.ReadMultiBuffer()
		ch <- ruplRes{mb, err}
	}()
	return ch
}

func ruplWait(t *testing.T, ch <-chan ruplRes) ruplRes {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("rupl: read did not return")
	}
	return ruplRes{}
}

func TestRateLinkReaderBoundaries(t *testing.T) {
	r := ruplNew(t, ruplOpen, 1<<20)
	var want []byte
	var mb buf.MultiBuffer
	for i, n := range []int{3, buf.Size, 1, buf.Size, 7} {
		b := ruplBuf(n, byte(i))
		want = append(want, b.Bytes()...)
		mb = append(mb, b)
	}
	r.src.steps = []ruplStep{{mb: mb}}
	rd := r.reader(rw.Stream)

	b, err := ruplOne(t, rd)
	if err != nil {
		t.Fatal(err)
	}
	got := append([]byte(nil), b.Bytes()...)
	b.Release()
	clear(mb) // the source reuses its slice; the reader must not depend on it
	rest, err := ruplDrain(t, rd)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
	if !bytes.Equal(append(got, rest...), want) {
		t.Fatal("stream bytes differ")
	}
	if _, err := rd.ReadMultiBuffer(); !errors.Is(err, io.EOF) || r.src.calls.Load() != 2 {
		t.Fatalf("EOF not sticky without reread: %v calls=%d", err, r.src.calls.Load())
	}
	sum := r.ev.sum()
	if sum.Offered != uint64(len(want)) || sum.Forwarded != uint64(len(want)) || sum.Blocked != 0 || sum.Dropped != 0 {
		t.Fatalf("events %+v", sum)
	}
	if n := r.ev.count(ruplOffered); n != 1 {
		t.Fatalf("Offered events = %d, want 1 per batch", n)
	}
	if n := r.ev.count(ruplForwarded); n != 5 {
		t.Fatalf("Forwarded events = %d, want 5", n)
	}
}

func TestRateLinkReaderPartialZeroWaitRefill(t *testing.T) {
	r := ruplNew(t, ruplSlow, 1<<20)
	orig := ruplBuf(10, 7)
	want := append([]byte(nil), orig.Bytes()...)
	r.src.steps = []ruplStep{{mb: buf.MultiBuffer{orig}}}
	rd := r.reader(rw.Stream)

	r.clk.fund(4)
	b, err := ruplOne(t, rd)
	if err != nil || !bytes.Equal(b.Bytes(), want[:4]) {
		t.Fatalf("partial grant: %v", err)
	}
	b.Release()

	done := ruplGo(rd)
	r.ev.wait(t, ruplBlocked)
	time.Sleep(30 * time.Millisecond) // several retries
	if c := r.src.calls.Load(); c != 1 {
		t.Fatalf("source reread while holding: %d calls", c)
	}
	if n := r.ev.count(ruplBlocked); n != 1 || r.ev.sum().Blocked != 6 {
		t.Fatalf("Blocked events=%d sum=%d, want one of 6", n, r.ev.sum().Blocked)
	}
	select {
	case <-done:
		t.Fatal("read returned without credit")
	default:
	}
	r.clk.fund(6)
	res := ruplWait(t, done)
	if res.err != nil || len(res.mb) != 1 || !bytes.Equal(res.mb[0].Bytes(), want[4:]) {
		t.Fatalf("refilled read: %v", res.err)
	}
	buf.ReleaseMulti(res.mb)
	if _, err := rd.ReadMultiBuffer(); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
	if s := r.ev.sum(); s.Offered != 10 || s.Forwarded != 10 {
		t.Fatalf("events %+v", s)
	}
}

func TestRateLinkReaderTerminalDrain(t *testing.T) {
	for name, tc := range map[string]struct{ src, want error }{
		"eof":   {io.EOF, io.EOF},
		"error": {ruplSecret, ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			r := ruplNew(t, ruplOpen, 1<<20)
			r.src.steps = []ruplStep{{mb: buf.MultiBuffer{ruplBuf(2, 1), ruplBuf(3, 2)}, err: tc.src}}
			rd := r.reader(rw.Stream)
			got, err := ruplDrain(t, rd)
			if len(got) != 5 || !errors.Is(err, tc.want) {
				t.Fatalf("drained %d bytes, err %v", len(got), err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatal("raw source error leaked")
			}
			if _, err2 := rd.ReadMultiBuffer(); !errors.Is(err2, tc.want) || r.src.calls.Load() != 1 {
				t.Fatalf("not sticky / reread: %v calls=%d", err2, r.src.calls.Load())
			}
		})
	}
}

func TestRateLinkReaderInvalidBatch(t *testing.T) {
	cases := map[string]func() []*buf.Buffer{
		"empty":   func() []*buf.Buffer { return nil },
		"nilslot": func() []*buf.Buffer { return []*buf.Buffer{ruplBuf(3, 1), nil} },
		"zero":    func() []*buf.Buffer { return []*buf.Buffer{ruplBuf(3, 1), buf.New()} },
		"dup": func() []*buf.Buffer {
			b := ruplBuf(3, 1)
			return []*buf.Buffer{b, b}
		},
		"many": func() []*buf.Buffer {
			s := make([]*buf.Buffer, 1025)
			for i := range s {
				s[i] = ruplBuf(1, 1)
			}
			return s
		},
		"udp-on-stream": func() []*buf.Buffer { return []*buf.Buffer{ruplDgram(3)} },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			r := ruplNew(t, ruplOpen, 1<<20)
			bufs := mk()
			r.src.steps = []ruplStep{{mb: buf.MultiBuffer(bufs)}}
			rd := r.reader(rw.Stream)
			for range 2 {
				if mb, err := rd.ReadMultiBuffer(); mb != nil || !errors.Is(err, ErrUnavailable) {
					t.Fatalf("got %v, %v", mb, err)
				}
			}
			if c := r.src.calls.Load(); c != 1 {
				t.Fatalf("source reread: %d", c)
			}
			if s := r.ev.sum(); s != (rw.Event{}) {
				t.Fatalf("events for invalid batch: %+v", s)
			}
			for _, b := range bufs {
				if b != nil && b.Len() != 0 {
					t.Fatal("buffer not released")
				}
			}
		})
	}
}

// Xray's SingleReader returns MultiBuffer{nil}, io.EOF on a clean end.
func TestRateLinkReaderSingleEOF(t *testing.T) {
	t.Run("nil-slot-eof", func(t *testing.T) {
		for _, mode := range []rw.Mode{rw.Stream, rw.Datagram} {
			r := ruplNew(t, ruplOpen, 1<<20)
			r.src.steps = []ruplStep{{mb: buf.MultiBuffer{nil}, err: io.EOF}}
			rd := r.reader(mode)
			for range 2 {
				if mb, err := rd.ReadMultiBuffer(); mb != nil || err != io.EOF {
					t.Fatalf("mode %v: got %v, %v", mode, mb, err)
				}
			}
			if c := r.src.calls.Load(); c != 1 {
				t.Fatalf("mode %v: source reread: %d", mode, c)
			}
			if s := r.ev.sum(); s != (rw.Event{}) || r.ev.count(func(rw.Event) bool { return true }) != 0 {
				t.Fatalf("mode %v: observation for clean EOF: %+v", mode, s)
			}
		}
	})
	reject := map[string]struct {
		mk  func() []*buf.Buffer
		err error
	}{
		"nil-slot-no-error": {
			mk: func() []*buf.Buffer { return []*buf.Buffer{nil} },
		},
		"data-nil-slot-eof": {
			mk:  func() []*buf.Buffer { return []*buf.Buffer{ruplBuf(3, 1), nil} },
			err: io.EOF,
		},
		"nil-slot-data-eof": {
			mk:  func() []*buf.Buffer { return []*buf.Buffer{nil, ruplBuf(3, 1)} },
			err: io.EOF,
		},
		"data-nil-slot-no-error": {
			mk: func() []*buf.Buffer { return []*buf.Buffer{ruplBuf(3, 1), nil} },
		},
	}
	for name, tc := range reject {
		t.Run(name, func(t *testing.T) {
			r := ruplNew(t, ruplOpen, 1<<20)
			bufs := tc.mk()
			r.src.steps = []ruplStep{{mb: buf.MultiBuffer(bufs), err: tc.err}}
			rd := r.reader(rw.Stream)
			for range 2 {
				if mb, err := rd.ReadMultiBuffer(); mb != nil || !errors.Is(err, ErrUnavailable) || errors.Is(err, io.EOF) {
					t.Fatalf("got %v, %v", mb, err)
				}
			}
			if c := r.src.calls.Load(); c != 1 {
				t.Fatalf("source reread: %d", c)
			}
			if n := r.ev.count(func(rw.Event) bool { return true }); n != 0 || r.ev.sum() != (rw.Event{}) {
				t.Fatalf("observation or debit for rejected batch: %d events", n)
			}
			for _, b := range bufs {
				if b != nil && b.Len() != 0 {
					t.Fatal("buffer not released")
				}
			}
		})
	}
}

func TestRateLinkReaderDatagramDropThenSmaller(t *testing.T) {
	r := ruplNew(t, ruplSlow, 1<<20)
	big, small := ruplDgram(100), ruplDgram(30)
	dst := small.UDP
	r.src.steps = []ruplStep{{mb: buf.MultiBuffer{big, small}}}
	rd := r.reader(rw.Datagram)
	r.clk.fund(50)

	b, err := ruplOne(t, rd)
	if err != nil || b != small || b.Len() != 30 || b.UDP != dst {
		t.Fatalf("want whole smaller datagram with metadata, err %v", err)
	}
	b.Release()
	if big.Len() != 0 {
		t.Fatal("dropped datagram not released")
	}
	if _, err := rd.ReadMultiBuffer(); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
	if s := r.ev.sum(); s != (rw.Event{Offered: 130, Forwarded: 30, Blocked: 100, Dropped: 100}) {
		t.Fatalf("events %+v", s)
	}
}

func TestRateLinkReaderRefusedDatagramsYield(t *testing.T) {
	r := ruplNew(t, ruplSlow, 1<<20)
	r.src.loop = func() buf.MultiBuffer { return buf.MultiBuffer{ruplDgram(100)} }
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	done := ruplGo(r.readerCtx(ctx, rw.Datagram))
	time.Sleep(100 * time.Millisecond)
	cancel()
	if res := ruplWait(t, done); res.mb != nil || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("got %v, %v", res.mb, res.err)
	}
	if c := r.src.calls.Load(); c > 10000 {
		t.Fatalf("tight loop on refused datagrams: %d source reads", c)
	}
}

func TestRateLinkReaderBoundedWaitCancelled(t *testing.T) {
	for name, want := range map[string]error{"cancel": context.Canceled, "deadline": context.DeadlineExceeded} {
		t.Run(name, func(t *testing.T) {
			r := ruplNew(t, ruplSlow, 1<<20)
			orig := ruplBuf(10, 1)
			r.src.steps = []ruplStep{{mb: buf.MultiBuffer{orig}}}
			ctx, cancel := context.WithCancel(r.ctx)
			defer cancel()
			if name == "deadline" {
				ctx, cancel = context.WithTimeout(r.ctx, 50*time.Millisecond)
				defer cancel()
			}
			rd := r.readerCtx(ctx, rw.Stream)
			done := ruplGo(rd)
			if name == "cancel" {
				r.ev.wait(t, ruplBlocked)
				cancel()
			}
			if res := ruplWait(t, done); res.mb != nil || !errors.Is(res.err, want) {
				t.Fatalf("got %v, %v", res.mb, res.err)
			}
			if orig.Len() != 0 {
				t.Fatal("tail retained after cancellation")
			}
			r.clk.fund(100)
			if mb, err := rd.ReadMultiBuffer(); mb != nil || !errors.Is(err, want) || r.src.calls.Load() != 1 {
				t.Fatalf("admission after cancel: %v, %v", mb, err)
			}
		})
	}
}

func TestRateLinkReaderBusyAndReentrant(t *testing.T) {
	t.Run("concurrent", func(t *testing.T) {
		r := ruplNew(t, ruplSlow, 1<<20)
		r.src.steps = []ruplStep{{mb: buf.MultiBuffer{ruplBuf(10, 1)}}}
		ctx, cancel := context.WithCancel(r.ctx)
		defer cancel()
		rd := r.readerCtx(ctx, rw.Stream)
		done := ruplGo(rd)
		r.ev.wait(t, ruplBlocked)
		if mb, err := rd.ReadMultiBuffer(); mb != nil || !errors.Is(err, ErrBusy) {
			t.Fatalf("got %v, %v", mb, err)
		}
		cancel()
		ruplWait(t, done)
	})
	t.Run("reentrant", func(t *testing.T) {
		r := ruplNew(t, ruplOpen, 1<<20)
		var rd *reader
		var errs []error
		reenter := func() {
			_, err := rd.ReadMultiBuffer()
			errs = append(errs, err)
		}
		r.src.steps = []ruplStep{{fn: reenter, mb: buf.MultiBuffer{ruplBuf(3, 1)}}}
		r.ev.hook = func(e rw.Event) {
			if e.Offered > 0 {
				reenter()
			}
		}
		rd = r.reader(rw.Stream)
		b, err := ruplOne(t, rd)
		if err != nil || b.Len() != 3 {
			t.Fatalf("outer read: %v", err)
		}
		b.Release()
		if len(errs) != 2 || !errors.Is(errs[0], ErrBusy) || !errors.Is(errs[1], ErrBusy) {
			t.Fatalf("reentrant errors: %v", errs)
		}
	})
}

func TestRateLinkReaderFailuresAreSticky(t *testing.T) {
	check := func(t *testing.T, rd *reader, bufs ...*buf.Buffer) {
		t.Helper()
		for range 2 {
			if mb, err := rd.ReadMultiBuffer(); mb != nil || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("got %v, %v", mb, err)
			}
		}
		for _, b := range bufs {
			if b.Len() != 0 {
				t.Fatal("buffer not released")
			}
		}
	}
	t.Run("clock", func(t *testing.T) {
		r := ruplNew(t, ruplSlow, 1<<20)
		b := ruplBuf(5, 1)
		r.src.steps = []ruplStep{{mb: buf.MultiBuffer{b}}}
		r.clk.ns.Store(1) // regression: limiter cannot verify time
		check(t, r.reader(rw.Stream), b)
		if r.src.calls.Load() != 1 {
			t.Fatal("source reread")
		}
	})
	t.Run("observer-panic", func(t *testing.T) {
		r := ruplNew(t, ruplOpen, 1<<20)
		b := ruplBuf(5, 1)
		r.src.steps = []ruplStep{{mb: buf.MultiBuffer{b}}}
		r.ev.hook = func(rw.Event) { panic("rupl: observer") }
		check(t, r.reader(rw.Stream), b)
	})
	t.Run("source-panic", func(t *testing.T) {
		r := ruplNew(t, ruplOpen, 1<<20)
		r.src.steps = []ruplStep{{boom: true}}
		rd := r.reader(rw.Stream)
		_, err := rd.ReadMultiBuffer()
		if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "rupl") {
			t.Fatalf("got %v", err)
		}
		check(t, rd)
	})
}

func TestRateLinkReaderCancelInObserverCommitsGrant(t *testing.T) {
	r := ruplNew(t, ruplOpen, 1<<20)
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	r.src.steps = []ruplStep{{mb: buf.MultiBuffer{ruplBuf(4, 1), ruplBuf(4, 9)}}}
	r.ev.hook = func(e rw.Event) {
		if e.Forwarded > 0 {
			cancel()
		}
	}
	rd := r.readerCtx(ctx, rw.Stream)
	b, err := ruplOne(t, rd)
	if err != nil || b.Len() != 4 {
		t.Fatalf("granted buffer must be committed: %v", err)
	}
	b.Release()
	if mb, err := rd.ReadMultiBuffer(); mb != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("next read: %v, %v", mb, err)
	}
}

func TestRateLinkReaderStopReleasesPending(t *testing.T) {
	r := ruplNew(t, ruplOpen, 1<<20)
	b1, b2 := ruplBuf(4, 1), ruplBuf(4, 2)
	r.src.steps = []ruplStep{{mb: buf.MultiBuffer{b1, b2}}}
	rd := r.reader(rw.Stream)
	got, err := ruplOne(t, rd)
	if err != nil {
		t.Fatal(err)
	}
	got.Release()
	rd.stop()
	rd.stop() // idempotent
	if b2.Len() != 0 {
		t.Fatal("idle pending not released by stop")
	}
	if mb, err := rd.ReadMultiBuffer(); mb != nil || err == nil {
		t.Fatalf("read after stop: %v, %v", mb, err)
	}
}

func TestRateLinkReaderStopRaces(t *testing.T) {
	t.Run("blocked-wait", func(t *testing.T) {
		for range 20 {
			r := ruplNew(t, ruplSlow, 1<<20)
			orig := ruplBuf(10, 1)
			r.src.steps = []ruplStep{{mb: buf.MultiBuffer{orig}}}
			ctx, cancel := context.WithCancel(r.ctx)
			rd := r.readerCtx(ctx, rw.Stream)
			done := ruplGo(rd)
			r.ev.wait(t, ruplBlocked)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); cancel() }()
			go func() { defer wg.Done(); rd.stop() }()
			wg.Wait()
			if res := ruplWait(t, done); res.mb != nil || res.err == nil {
				t.Fatalf("got %v, %v", res.mb, res.err)
			}
			if orig.Len() != 0 {
				t.Fatal("tail leaked")
			}
		}
	})
	t.Run("in-callbacks", func(t *testing.T) {
		for _, where := range []string{"source", "observer"} {
			r := ruplNew(t, ruplOpen, 1<<20)
			b1, b2 := ruplBuf(4, 1), ruplBuf(4, 2)
			var rd *reader
			stopNow := func() {
				done := make(chan struct{})
				go func() { rd.stop(); close(done) }()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("stop blocked during in-flight read")
				}
			}
			step := ruplStep{mb: buf.MultiBuffer{b1, b2}}
			if where == "source" {
				step.fn = stopNow
			} else {
				r.ev.hook = func(e rw.Event) {
					if e.Offered > 0 {
						stopNow()
					}
				}
			}
			r.src.steps = []ruplStep{step}
			rd = r.reader(rw.Stream)
			buf.ReleaseMulti(func() buf.MultiBuffer { mb, _ := rd.ReadMultiBuffer(); return mb }())
			if mb, err := rd.ReadMultiBuffer(); mb != nil || err == nil {
				t.Fatalf("%s: read after stop: %v, %v", where, mb, err)
			}
			if b1.Len() != 0 || b2.Len() != 0 {
				t.Fatalf("%s: buffers not cleaned up", where)
			}
		}
	})
}
