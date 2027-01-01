package ratewriter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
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

// These journeys use real loopback sockets. Event counts are local handoff
// observations (bytes given to the downstream writer), not physical goodput;
// goodput is proven only by what the independent receiver actually reads.

var (
	rjA1    = f.Alias{Protocol: f.VLESS, Name: "a1"}
	rjA2    = f.Alias{Protocol: f.VLESS, Name: "a2"}
	rjScope = f.Scope{Key: f.Key{Chain: "rj-chain", Direction: f.Down}, Real: "rj-real"}
)

const rjWait = 5 * time.Second

// rjLimiter builds a limiter with two VLESS aliases of one subscription,
// shaped 50 B/s with burst 50, driven by a controlled monotonic clock.
func rjLimiter(t *testing.T, clk *atomic.Uint64) *rb.Limiter {
	t.Helper()
	cfg := f.DirectionConfig{
		Scope:       rjScope,
		CapacityBps: f.Bytes(100),
		Bindings: []f.Binding{
			{Alias: rjA1, Subscription: "A"},
			{Alias: rjA2, Subscription: "A"},
		},
	}
	initial := []g.Cell{{
		Key:   g.Key{Subscription: "A", Protocol: f.VLESS},
		Limit: g.Limit{Bps: f.Bytes(50)},
	}}
	lim, err := rb.New(cfg, "rj-gen", initial, 50, clk.Load)
	if err != nil {
		t.Fatalf("ratebucket.New: %v", err)
	}
	return lim
}

// rjRec is a nonblocking observer accumulating event totals.
type rjRec struct {
	mu  sync.Mutex
	tot Event
	sig chan Event
}

func rjNewRec() *rjRec { return &rjRec{sig: make(chan Event, 64)} }

func (r *rjRec) observe(e Event) {
	r.mu.Lock()
	r.tot.Offered += e.Offered
	r.tot.Forwarded += e.Forwarded
	r.tot.Dropped += e.Dropped
	r.tot.Blocked += e.Blocked
	r.mu.Unlock()
	select {
	case r.sig <- e:
	default:
	}
}

func (r *rjRec) total() Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tot
}

// waitBlocked waits for a Blocked observation (a synchronized event, not a sleep).
func (r *rjRec) waitBlocked(t *testing.T) {
	t.Helper()
	timer := time.NewTimer(rjWait)
	defer timer.Stop()
	for {
		select {
		case e := <-r.sig:
			if e.Blocked > 0 {
				return
			}
		case <-timer.C:
			t.Fatal("timed out waiting for blocked event")
		}
	}
}

func rjPayload(seed byte, n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = seed + byte(i)
	}
	return p
}

func rjBuf(t *testing.T, p []byte) *buf.Buffer {
	t.Helper()
	b := buf.New()
	if _, err := b.Write(p); err != nil {
		t.Fatalf("buffer write: %v", err)
	}
	return b
}

// rjPair returns a connected loopback TCP pair: the sender side and the
// independent receiving side. Both are closed at cleanup.
func rjPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	if err := ln.(*net.TCPListener).SetDeadline(time.Now().Add(rjWait)); err != nil {
		t.Fatalf("listener deadline: %v", err)
	}
	cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { cli.Close() })
	srv, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	dl := time.Now().Add(2 * rjWait)
	if cli.SetDeadline(dl) != nil || srv.SetDeadline(dl) != nil {
		t.Fatal("conn deadline")
	}
	return cli, srv
}

// rjQuiet asserts nothing arrives within a short bound (supplemental check;
// the ordering proof uses the synchronized blocked event).
func rjQuiet(t *testing.T, c net.Conn) {
	t.Helper()
	if err := c.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("read deadline: %v", err)
	}
	p := make([]byte, 256)
	n, err := c.Read(p)
	var ne net.Error
	if n != 0 || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("unexpected receive: n=%d err=%v", n, err)
	}
}

// rjReadEOF reads the receiving side to EOF with a bound.
func rjReadEOF(t *testing.T, c net.Conn) []byte {
	t.Helper()
	if err := c.SetReadDeadline(time.Now().Add(rjWait)); err != nil {
		t.Fatalf("read deadline: %v", err)
	}
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read to EOF: %v", err)
	}
	return b
}

func TestRateWriterJourneyStreamTwoAliasesShared(t *testing.T) {
	var clk atomic.Uint64
	lim := rjLimiter(t, &clk)
	ctx, cancel := context.WithTimeout(context.Background(), 2*rjWait)
	defer cancel()

	cli1, srv1 := rjPair(t)
	cli2, srv2 := rjPair(t)
	rec1, rec2 := rjNewRec(), rjNewRec()
	w1, err := New(ctx, buf.NewWriter(cli1), lim, rjA1, Stream, rec1.observe)
	if err != nil {
		t.Fatalf("New w1: %v", err)
	}
	w2, err := New(ctx, buf.NewWriter(cli2), lim, rjA2, Stream, rec2.observe)
	if err != nil {
		t.Fatalf("New w2: %v", err)
	}
	p1, p2 := rjPayload(1, 50), rjPayload(101, 50)

	// One simulated second: the shared 50-byte credit goes to the first writer.
	clk.Store(f.TickNS)
	if err := w1.WriteMultiBuffer(buf.MultiBuffer{rjBuf(t, p1)}); err != nil {
		t.Fatalf("w1 write: %v", err)
	}
	if got, want := rec1.total(), (Event{Offered: 50, Forwarded: 50}); got != want {
		t.Fatalf("w1 events %+v, want %+v", got, want)
	}
	if err := cli1.Close(); err != nil {
		t.Fatalf("close c1: %v", err)
	}
	if got := rjReadEOF(t, srv1); !bytes.Equal(got, p1) {
		t.Fatalf("receiver 1 got %d bytes, want exact 50", len(got))
	}

	// The second writer shares the drained bucket and must block.
	done := make(chan error, 1)
	b2 := rjBuf(t, p2)
	go func() { done <- w2.WriteMultiBuffer(buf.MultiBuffer{b2}) }()
	rec2.waitBlocked(t)

	// Before fake time advances, only the first 50 bytes exist anywhere.
	rjQuiet(t, srv2)
	select {
	case err := <-done:
		t.Fatalf("w2 finished early: %v", err)
	default:
	}
	if got, want := rec2.total(), (Event{Offered: 50, Blocked: 50}); got != want {
		t.Fatalf("w2 waiting events %+v, want %+v (blocked once, no forward)", got, want)
	}

	// Next simulated second: the second writer is released.
	clk.Store(2 * f.TickNS)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("w2 write: %v", err)
		}
	case <-time.After(rjWait):
		t.Fatal("w2 did not finish after credit")
	}
	if err := cli2.Close(); err != nil {
		t.Fatalf("close c2: %v", err)
	}

	if got := rjReadEOF(t, srv2); !bytes.Equal(got, p2) {
		t.Fatalf("receiver 2 got %d bytes, want exact 50", len(got))
	}
	if got, want := rec2.total(), (Event{Offered: 50, Forwarded: 50, Blocked: 50}); got != want {
		t.Fatalf("w2 final events %+v, want %+v", got, want)
	}
	if got, want := rec1.total(), (Event{Offered: 50, Forwarded: 50}); got != want {
		t.Fatalf("w1 final events %+v, want %+v", got, want)
	}

	// Repeated waits charged nothing: exactly 100 bytes were debited in total.
	if n, err := lim.Admit(rjA1, 1); err != nil || n != 0 {
		t.Fatalf("residual credit Admit = %d,%v; want 0,nil", n, err)
	}
}

func TestRateWriterJourneyDatagramAdmitOneDropOne(t *testing.T) {
	var clk atomic.Uint64
	lim := rjLimiter(t, &clk)
	ctx, cancel := context.WithTimeout(context.Background(), 2*rjWait)
	defer cancel()

	recv, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("udp listen: %v", err)
	}
	defer recv.Close()
	send, err := net.DialUDP("udp", nil, recv.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("udp dial: %v", err)
	}
	defer send.Close()
	if err := send.SetWriteDeadline(time.Now().Add(rjWait)); err != nil {
		t.Fatalf("write deadline: %v", err)
	}

	rec := rjNewRec()
	w, err := New(ctx, buf.NewWriter(send), lim, rjA1, Datagram, rec.observe)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d1, d2 := rjPayload(33, 50), rjPayload(77, 50)
	b1, b2 := rjBuf(t, d1), rjBuf(t, d2)
	b1.UDP = &xnet.Destination{Port: 9}
	b2.UDP = &xnet.Destination{Port: 9}

	clk.Store(f.TickNS)
	// Refusing the second datagram is an intentional drop: no error.
	if err := w.WriteMultiBuffer(buf.MultiBuffer{b1, b2}); err != nil {
		t.Fatalf("datagram write: %v", err)
	}

	p := make([]byte, 2048)
	if err := recv.SetReadDeadline(time.Now().Add(rjWait)); err != nil {
		t.Fatalf("read deadline: %v", err)
	}
	n, _, err := recv.ReadFrom(p)
	if err != nil || !bytes.Equal(p[:n], d1) {
		t.Fatalf("receive = %d,%v; want exact first datagram", n, err)
	}
	if err := recv.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("quiet deadline: %v", err)
	}
	var ne net.Error
	if n, _, err := recv.ReadFrom(p); err == nil || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("dropped datagram arrived or bad error: n=%d err=%v", n, err)
	}

	want := Event{Offered: 100, Forwarded: 50, Blocked: 50, Dropped: 50}
	if got := rec.total(); got != want {
		t.Fatalf("events %+v, want %+v", got, want)
	}
}

func TestRateWriterJourneyStreamCanceledPartialDelivery(t *testing.T) {
	var clk atomic.Uint64
	lim := rjLimiter(t, &clk)
	ctx, cancel := context.WithTimeout(context.Background(), 2*rjWait)
	defer cancel()

	cli, srv := rjPair(t)
	rec := rjNewRec()
	w, err := New(ctx, buf.NewWriter(cli), lim, rjA1, Stream, rec.observe)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	payload := rjPayload(9, 100)

	clk.Store(f.TickNS)
	done := make(chan error, 1)
	pb := rjBuf(t, payload)
	go func() { done <- w.WriteMultiBuffer(buf.MultiBuffer{pb}) }()
	rec.waitBlocked(t) // 50 handed off, remaining 50 blocked at zero grant
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(rjWait):
		t.Fatal("write did not return after cancellation")
	}
	if err := cli.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Even with ample credit afterwards, nothing more may be sent.
	clk.Store(5 * f.TickNS)
	if got := rjReadEOF(t, srv); !bytes.Equal(got, payload[:50]) {
		t.Fatalf("receiver got %d bytes, want exactly the delivered 50-byte prefix", len(got))
	}
	if got, want := rec.total(), (Event{Offered: 100, Forwarded: 50, Blocked: 50}); got != want {
		t.Fatalf("events %+v, want %+v", got, want)
	}
	// After refilling to full over five seconds, a full burst is available;
	// this proves only continued availability, not earlier accounting.
	if n, err := lim.Admit(rjA1, 100); err != nil || n != 50 {
		t.Fatalf("post-cancel Admit = %d,%v; want 50,nil", n, err)
	}
}
