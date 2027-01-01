// Package ratewriter provides optional local byte shaping around a
// buf.Writer, paired with a ratebucket.Limiter.
//
// Counts reported to Observe are local handoff observations, not end-to-end
// delivery or physical goodput. The caller bounds downstream I/O
// independently, owns Close/Interrupt of the downstream writer, and must not
// retain a Writer beyond the lifetime of its context. An Observe callback
// must be nonblocking and must not call back into the Writer.
package ratewriter

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"

	"github.com/xtls/xray-core/common/buf"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	rb "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratebucket"
)

// Mode selects stream or datagram semantics. The caller supplies it; it is
// never derived from user input.
type Mode uint8

const (
	// Stream shapes buffers as a byte stream and may split them.
	Stream Mode = iota + 1
	// Datagram forwards each buffer whole or drops it, preserving metadata.
	Datagram
)

// Fixed sentinel errors. They carry no diagnostics.
var (
	ErrInvalid     = errors.New("ratewriter: invalid")
	ErrBusy        = errors.New("ratewriter: busy")
	ErrUnavailable = errors.New("ratewriter: unavailable")
	ErrWrite       = errors.New("ratewriter: write failed")
)

// Event carries local handoff deltas; zero fields are semantically omitted.
type Event struct {
	Offered, Forwarded, Dropped, Blocked uint64
}

// Observe receives events. It must be trusted and nonblocking.
type Observe func(Event)

const (
	rwCoreMaxBuffers = 1024
	rwCoreMaxTotal   = int64(4 << 20)
)

// Writer implements buf.Writer. Use one Writer per flow; flows share a
// limiter. The zero value is invalid. The gate is pointer-backed, so copies
// share it and still exclude each other.
type Writer struct {
	ctx     context.Context
	next    buf.Writer
	limiter *rb.Limiter
	alias   f.Alias
	mode    Mode
	observe Observe

	gate *atomic.Bool
}

var _ buf.Writer = (*Writer)(nil)

func rwCoreNilWriter(w buf.Writer) bool {
	if w == nil {
		return true
	}
	v := reflect.ValueOf(w)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Func, reflect.Chan, reflect.Slice,
		reflect.Interface, reflect.UnsafePointer:
		return v.IsNil()
	}
	return false
}

func rwCoreValidAlias(a f.Alias) bool {
	return a.Protocol == f.VLESS && a.Name != ""
}

// New creates a Writer. ctx must be live and carry a deadline. It performs no
// I/O and reads no clock.
func New(ctx context.Context, next buf.Writer, limiter *rb.Limiter, alias f.Alias, mode Mode, observe Observe) (*Writer, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, ErrInvalid
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, ErrInvalid
	}
	if rwCoreNilWriter(next) || limiter == nil || !rwCoreValidAlias(alias) ||
		(mode != Stream && mode != Datagram) {
		return nil, ErrInvalid
	}
	return &Writer{
		ctx:     ctx,
		next:    next,
		limiter: limiter,
		alias:   alias,
		mode:    mode,
		observe: observe,
		gate:    new(atomic.Bool),
	}, nil
}

// rwCoreRelease releases every distinct non-nil buffer once and nils all slots,
// in linear time. The map is used only to detect repeated pointers.
func rwCoreRelease(mb buf.MultiBuffer) {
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

func (w *Writer) rwCoreValid() bool {
	return w != nil && w.gate != nil && w.ctx != nil && !rwCoreNilWriter(w.next) &&
		w.limiter != nil && rwCoreValidAlias(w.alias) &&
		(w.mode == Stream || w.mode == Datagram)
}

// rwCorePreflight validates the whole batch without side effects.
func (w *Writer) rwCorePreflight(mb buf.MultiBuffer) bool {
	if len(mb) > rwCoreMaxBuffers {
		return false
	}
	seen := make(map[*buf.Buffer]struct{}, len(mb))
	var total int64
	for _, b := range mb {
		if b == nil {
			return false
		}
		if _, dup := seen[b]; dup {
			return false
		}
		seen[b] = struct{}{}
		n := int64(b.Len())
		if n <= 0 {
			return false
		}
		total += n
		if total > rwCoreMaxTotal {
			return false
		}
		if w.mode == Stream && b.UDP != nil {
			return false
		}
	}
	return true
}

// WriteMultiBuffer takes ownership of mb and releases whatever is not
// transferred downstream. Overlapping calls return ErrBusy.
//
// Limits: a batch holds at most 1024 buffers and at most 4 MiB (4<<20 bytes)
// in total. Larger batches are rejected with ErrInvalid.
//
// Empty slot vs empty batch: a nil slot or a buffer of zero length inside a
// batch is invalid (ErrInvalid, whole batch rejected, nothing forwarded). An
// empty batch (len(mb) == 0) is valid and is a no-op returning nil, provided
// the context is live. Duplicate pointers within a batch are invalid.
//
// Event semantics (counts are local handoff observations, not delivery):
// Offered counts what the caller presented, Forwarded what was handed to the
// downstream writer, Dropped what was discarded locally instead of being
// forwarded (Datagram buffers are forwarded whole or dropped), and Blocked
// what was held back by the limiter. Zero fields are omitted, and batches
// rejected before processing produce no events.
//
// The shared gate is held until all cleanup is complete, including release
// of untransferred buffers after a panic.
func (w *Writer) WriteMultiBuffer(mb buf.MultiBuffer) (err error) {
	validated := false
	acquired := false
	defer func() {
		if r := recover(); r != nil {
			err = ErrUnavailable
		}
		if validated {
			// A validated batch has no duplicates and no nil slots
			// that need deduplication; plain release is exact.
			buf.ReleaseMulti(mb)
		} else {
			rwCoreRelease(mb)
		}
		if acquired {
			w.gate.Store(false)
		}
	}()
	if !w.rwCoreValid() {
		return ErrInvalid
	}
	if !w.gate.CompareAndSwap(false, true) {
		return ErrBusy
	}
	acquired = true
	if !w.rwCorePreflight(mb) {
		return ErrInvalid
	}
	validated = true
	if e := w.ctx.Err(); e != nil {
		return e
	}
	if len(mb) == 0 {
		return nil
	}
	return w.send(mb)
}
