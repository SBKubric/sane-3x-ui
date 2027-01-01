package ratelink

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/common/buf"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	rb "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratebucket"
	rw "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratewriter"
)

const (
	rlReadMaxBuffers = 1024
	rlReadMaxTotal   = int64(4 << 20)
	rlReadWait       = 5 * time.Millisecond
	rlReadMaxDrops   = 8
)

// reader shapes a pull-based buf.Reader. It owns at most one validated source
// batch. The batch lives in cur/rest under mu; the buffer being worked on is
// checked out of that state so stop never touches it, and its owner releases
// it on exit. The mutex is never held across src, observer, limiter or waits.
type reader struct {
	ctx     context.Context
	src     buf.Reader
	limiter *rb.Limiter
	alias   f.Alias
	mode    rw.Mode
	observe rw.Observe

	busy atomic.Bool

	mu      sync.Mutex
	stopped bool
	cur     *buf.Buffer     // partially consumed head, if any
	rest    buf.MultiBuffer // unconsumed tail

	// Owned by the single in-flight read (serialized by busy).
	err     error // sticky terminal error
	final   error // src terminal error, delivered after the tail drains
	blocked *buf.Buffer
	drops   int
}

var _ buf.Reader = (*reader)(nil)

func newReader(ctx context.Context, src buf.Reader, limiter *rb.Limiter, alias f.Alias, mode rw.Mode, observe rw.Observe) *reader {
	return &reader{ctx: ctx, src: src, limiter: limiter, alias: alias, mode: mode, observe: observe}
}

// rlReadRelease releases each distinct non-nil buffer once and clears slots.
// It is for unvalidated source batches, so the map is not presized.
func rlReadRelease(mb buf.MultiBuffer) {
	var seen map[*buf.Buffer]struct{}
	for i, b := range mb {
		mb[i] = nil
		if b == nil {
			continue
		}
		if seen == nil {
			seen = make(map[*buf.Buffer]struct{})
		}
		if _, dup := seen[b]; dup {
			continue
		}
		seen[b] = struct{}{}
		b.Release()
	}
}

// stop releases idle retained input. It never blocks and does not wait for
// source callbacks. A read in flight releases its own checked-out buffer when
// it exits. Safe to call repeatedly.
func (r *reader) stop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.stopped = true
	cur, rest := r.cur, r.rest
	r.cur, r.rest = nil, nil
	r.mu.Unlock()
	if cur != nil {
		cur.Release()
	}
	buf.ReleaseMulti(rest)
}

func (r *reader) releaseAll() {
	r.mu.Lock()
	cur, rest := r.cur, r.rest
	r.cur, r.rest = nil, nil
	r.mu.Unlock()
	if cur != nil {
		cur.Release()
	}
	buf.ReleaseMulti(rest)
}

func (r *reader) isStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

// take checks the next buffer out of the retained batch, or returns nil.
func (r *reader) take() *buf.Buffer {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil
	}
	if h := r.cur; h != nil {
		r.cur = nil
		return h
	}
	if len(r.rest) == 0 {
		return nil
	}
	h := r.rest[0]
	r.rest[0] = nil
	r.rest = r.rest[1:]
	if len(r.rest) == 0 {
		r.rest = nil
	}
	return h
}

// put returns a checked-out buffer, or releases it if the reader was stopped.
func (r *reader) put(h *buf.Buffer) {
	r.mu.Lock()
	if !r.stopped {
		r.cur = h
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	h.Release()
}

// store retains a validated batch; it reports false (after releasing) if stopped.
func (r *reader) store(mb buf.MultiBuffer) bool {
	r.mu.Lock()
	if !r.stopped {
		r.cur, r.rest = nil, mb
		r.mu.Unlock()
		return true
	}
	r.mu.Unlock()
	buf.ReleaseMulti(mb)
	return false
}

// validate checks a whole batch and returns its byte total.
func (r *reader) validate(mb buf.MultiBuffer) (int64, bool) {
	if len(mb) > rlReadMaxBuffers {
		return 0, false
	}
	seen := make(map[*buf.Buffer]struct{}, len(mb))
	var total int64
	for _, b := range mb {
		if b == nil {
			return 0, false
		}
		if _, dup := seen[b]; dup {
			return 0, false
		}
		seen[b] = struct{}{}
		n := int64(b.Len())
		if n <= 0 {
			return 0, false
		}
		total += n
		if total > rlReadMaxTotal {
			return 0, false
		}
		if r.mode == rw.Stream && b.UDP != nil {
			return 0, false
		}
	}
	return total, true
}

func (r *reader) emit(e rw.Event) error {
	if r.observe != nil {
		r.observe(e)
	}
	return r.ctx.Err()
}

func (r *reader) wait() error {
	t := time.NewTimer(rlReadWait)
	defer t.Stop()
	select {
	case <-r.ctx.Done():
		return r.ctx.Err()
	case <-t.C:
		return nil
	}
}

// fill reads one source batch; the retained state must be empty.
func (r *reader) fill() error {
	if r.isStopped() {
		r.err = ErrUnavailable
		return r.err
	}
	if e := r.ctx.Err(); e != nil { // last step before a blocking source read
		return e
	}
	mb, err := r.src.ReadMultiBuffer()
	if e := r.ctx.Err(); e != nil {
		rlReadRelease(mb)
		return e
	}
	// buf.SingleReader reports a clean end as MultiBuffer{nil}, io.EOF. Treat
	// only that exact shape as an empty EOF; other nil slots stay invalid.
	if len(mb) == 1 && mb[0] == nil && err == io.EOF {
		mb = nil
	}
	total, ok := r.validate(mb)
	if !ok {
		rlReadRelease(mb)
		r.err = ErrUnavailable
		return r.err
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			r.final = io.EOF
		} else {
			r.final = ErrUnavailable
		}
	}
	if len(mb) == 0 {
		if err == nil {
			r.err = ErrUnavailable
			return r.err
		}
		return nil
	}
	// Do not retain the source's slice; it may be reused after this call.
	own := append(buf.MultiBuffer(nil), mb...)
	if !r.store(own) {
		if e := r.ctx.Err(); e != nil {
			return e
		}
		r.err = ErrUnavailable
		return r.err
	}
	return r.emit(rw.Event{Offered: uint64(total)})
}

// ReadMultiBuffer returns at most one admitted buffer per call. Concurrent or
// reentrant calls get ErrBusy.
func (r *reader) ReadMultiBuffer() (res buf.MultiBuffer, err error) {
	if r == nil || r.ctx == nil || r.src == nil || r.limiter == nil ||
		(r.mode != rw.Stream && r.mode != rw.Datagram) {
		return nil, ErrUnavailable
	}
	if !r.busy.CompareAndSwap(false, true) {
		return nil, ErrBusy
	}
	var h, out *buf.Buffer // h: checked out of retained state; out: granted
	defer func() {
		if p := recover(); p != nil {
			r.err = ErrUnavailable
			res, err = nil, ErrUnavailable
			if out != nil {
				out.Release()
			}
			if h != nil {
				h.Release()
				h = nil
			}
		}
		if h != nil {
			r.put(h)
		}
		if res == nil {
			r.releaseAll()
		}
		r.busy.Store(false)
	}()

	fail := func(e error) (buf.MultiBuffer, error) {
		if r.err == nil {
			r.err = e
		}
		return nil, e
	}

	for {
		if e := r.ctx.Err(); e != nil {
			return nil, e
		}
		if r.err != nil {
			return nil, r.err
		}
		if r.isStopped() {
			return fail(ErrUnavailable)
		}
		if h == nil {
			if h = r.take(); h == nil {
				if r.isStopped() { // stopped after the check above
					if e := r.ctx.Err(); e != nil {
						return nil, e
					}
					return fail(ErrUnavailable)
				}
				if r.final != nil {
					return fail(r.final)
				}
				if e := r.fill(); e != nil {
					return nil, e
				}
				continue
			}
		}

		if r.mode == rw.Datagram {
			n := uint64(h.Len())
			if ce := r.ctx.Err(); ce != nil {
				return nil, ce
			}
			ok, e := r.limiter.AdmitAll(r.alias, n)
			if ce := r.ctx.Err(); ce != nil {
				return nil, ce
			}
			if e != nil {
				return fail(ErrUnavailable)
			}
			if ok {
				out, h = h, nil
				r.drops = 0
				r.emit(rw.Event{Forwarded: n}) // cancellation surfaces on the next read
				return buf.MultiBuffer{out}, nil
			}
			h.Release()
			h = nil
			if ce := r.emit(rw.Event{Blocked: n, Dropped: n}); ce != nil {
				return nil, ce
			}
			if r.drops++; r.drops >= rlReadMaxDrops {
				r.drops = 0
				if ce := r.wait(); ce != nil {
					return nil, ce
				}
			}
			continue
		}

		n := int(h.Len())
		req := n
		if req > buf.Size {
			req = buf.Size
		}
		if ce := r.ctx.Err(); ce != nil {
			return nil, ce
		}
		g, e := r.limiter.Admit(r.alias, uint64(req))
		if ce := r.ctx.Err(); ce != nil {
			return nil, ce
		}
		if e != nil || g > uint64(req) {
			return fail(ErrUnavailable)
		}
		if g == 0 {
			if r.blocked != h {
				r.blocked = h
				if ce := r.emit(rw.Event{Blocked: uint64(n)}); ce != nil {
					return nil, ce
				}
			}
			if ce := r.wait(); ce != nil {
				return nil, ce
			}
			continue
		}
		if int(g) == n {
			if ce := r.ctx.Err(); ce != nil {
				return nil, ce // h stays retained; nothing detached
			}
			out, h = h, nil
			r.blocked = nil
		} else {
			nb := buf.New()
			if wn, we := nb.Write(h.BytesTo(int32(g))); we != nil || wn != int(g) {
				nb.Release()
				return fail(ErrUnavailable)
			}
			if ce := r.ctx.Err(); ce != nil {
				nb.Release()
				return nil, ce
			}
			out = nb
			h.Advance(int32(g))
		}
		r.emit(rw.Event{Forwarded: g}) // cancellation surfaces on the next read
		return buf.MultiBuffer{out}, nil
	}
}
