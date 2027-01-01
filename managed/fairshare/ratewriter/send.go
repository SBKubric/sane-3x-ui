package ratewriter

import (
	"time"

	"github.com/xtls/xray-core/common/buf"
)

// rwSendRetry is the fixed real-time interval between retries of a zero grant.
const rwSendRetry = 5 * time.Millisecond

// rwSendEmit delivers one event to the optional observer. A panicking observer
// fails closed with ErrUnavailable. The observer must be nonblocking; it is
// never called with a limiter lock held.
func (w *Writer) rwSendEmit(e Event) (err error) {
	if w.observe == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			err = ErrUnavailable
		}
	}()
	w.observe(e)
	return nil
}

// rwSendHandoff transfers ownership of mb to the downstream writer. Any error
// or panic maps to the fixed ErrWrite. The caller must not touch mb's buffers
// afterwards. Downstream I/O is bounded by the caller, not by this package.
func (w *Writer) rwSendHandoff(mb buf.MultiBuffer) (err error) {
	defer func() {
		if recover() != nil {
			err = ErrWrite
		}
	}()
	if w.next.WriteMultiBuffer(mb) != nil {
		return ErrWrite
	}
	return nil
}

// rwSendForward hands one detached buffer to next (slot already cleared by the
// caller). If cancellation is seen before handoff, the unsent buffer is
// released here. After a successful handoff it reports Forwarded and only
// afterwards cancellation, so the sent count survives cancellation.
func (w *Writer) rwSendForward(b *buf.Buffer, n uint64) error {
	if err := w.ctx.Err(); err != nil {
		b.Release()
		return err
	}
	if err := w.rwSendHandoff(buf.MultiBuffer{b}); err != nil {
		return err
	}
	if err := w.rwSendEmit(Event{Forwarded: n}); err != nil {
		return err
	}
	return w.ctx.Err()
}

// rwSendWait sleeps one retry interval or until the context ends.
func (w *Writer) rwSendWait() error {
	t := time.NewTimer(rwSendRetry)
	defer t.Stop()
	select {
	case <-w.ctx.Done():
	case <-t.C:
	}
	return w.ctx.Err()
}

// send forwards a preflight-validated batch. The caller (WriteMultiBuffer)
// holds the busy gate and releases every pointer still present in mb.
// Events are local handoff observations, not end-to-end counts.
func (w *Writer) send(mb buf.MultiBuffer) error {
	if len(mb) == 0 {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	var total int64
	for _, b := range mb {
		if b != nil {
			total += int64(b.Len())
		}
	}
	if err := w.rwSendEmit(Event{Offered: uint64(total)}); err != nil {
		return err
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	for i := range mb {
		b := mb[i]
		if b == nil {
			continue
		}
		var err error
		if w.mode == Datagram {
			err = w.rwSendDatagram(mb, i)
		} else {
			err = w.rwSendStream(mb, i)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// rwSendDatagram admits one whole packet or drops it intentionally.
func (w *Writer) rwSendDatagram(mb buf.MultiBuffer, i int) error {
	b := mb[i]
	n := uint64(b.Len())
	if err := w.ctx.Err(); err != nil {
		return err
	}
	ok, lerr := w.limiter.AdmitAll(w.alias, n)
	if err := w.ctx.Err(); err != nil {
		return err // any admitted credit is not refunded
	}
	if lerr != nil {
		return ErrUnavailable
	}
	if !ok {
		mb[i] = nil
		b.Release()
		if err := w.rwSendEmit(Event{Blocked: n, Dropped: n}); err != nil {
			return err
		}
		return w.ctx.Err()
	}
	mb[i] = nil
	return w.rwSendForward(b, n)
}

// rwSendStream forwards one buffer in grants of at most buf.Size bytes.
func (w *Writer) rwSendStream(mb buf.MultiBuffer, i int) error {
	b := mb[i]
	blocked := false
	for b.Len() > 0 {
		rem := b.Len()
		req := rem
		if req > buf.Size {
			req = buf.Size
		}
		if err := w.ctx.Err(); err != nil {
			return err
		}
		g, lerr := w.limiter.Admit(w.alias, uint64(req))
		if err := w.ctx.Err(); err != nil {
			return err // in-flight grant is charged, nothing more is sent
		}
		if lerr != nil || g > uint64(req) {
			return ErrUnavailable
		}
		if g == 0 {
			if !blocked {
				blocked = true
				if err := w.rwSendEmit(Event{Blocked: uint64(rem)}); err != nil {
					return err
				}
				if err := w.ctx.Err(); err != nil {
					return err
				}
			}
			if err := w.rwSendWait(); err != nil {
				return err
			}
			continue
		}
		n := int32(g)
		if n == rem {
			mb[i] = nil
			return w.rwSendForward(b, g)
		}
		frag := buf.New()
		part := b.BytesTo(n)
		if wrote, err := frag.Write(part); err != nil || wrote != len(part) {
			frag.Release()
			return ErrUnavailable
		}
		b.Advance(n)
		if err := w.rwSendForward(frag, g); err != nil {
			return err
		}
	}
	// Fully sent in fragments: release the drained original exactly once.
	mb[i] = nil
	b.Release()
	return nil
}
