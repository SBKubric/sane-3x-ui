// Package ratelink attaches opt-in, bidirectional payload rate limiting to one
// already authenticated VLESS link on a REAL.
//
// Trust: Attach performs no authentication, configuration or registration.
// The authority supplies an immutable, verified Binding, and ctx must carry the
// trusted session.Inbound that the VLESS inbound already authenticated. User
// hints, IP, SNI and VlessRoute are never consulted. All matching is exact;
// nothing is trimmed or normalized.
//
// Close must be called explicitly, even when the later dispatch fails. It
// cancels the link and releases only input retained by the reader. It never
// closes raw endpoints: the caller bounds their I/O and owns closing or
// interrupting them.
package ratelink

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/common/uuid"
	"github.com/xtls/xray-core/proxy/vless"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	rb "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratebucket"
	rw "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/ratewriter"
)

// Fixed sentinel errors. They carry no diagnostics.
var (
	ErrInvalid     = errors.New("ratelink: invalid")
	ErrUnavailable = errors.New("ratelink: unavailable")
	ErrBusy        = errors.New("ratelink: busy")
)

// Binding is the immutable verified identity and limiter pair for one link.
// Up limits client-to-target payload, Down limits target-to-client payload.
type Binding struct {
	Chain, Real, Generation, Tag, Email string
	ID                                  uuid.UUID
	User                                f.Binding
	Up, Down                            *rb.Limiter
}

// Link holds the shaped ends of one attached flow. Reader replaces the source
// and Writer replaces the destination. Copies share one lifecycle.
type Link struct {
	Reader buf.Reader
	Writer buf.Writer

	life *linkLife
}

type linkLife struct {
	once   sync.Once
	cancel context.CancelFunc
	rd     *reader
}

// Close cancels the link and releases retained input. It is idempotent,
// nil-safe and safe for concurrent use. It never closes raw endpoints.
func (l *Link) Close() error {
	if l == nil || l.life == nil {
		return nil
	}
	life := l.life
	life.once.Do(func() {
		if life.cancel != nil {
			life.cancel()
		}
		if life.rd != nil {
			life.rd.stop()
		}
	})
	return nil
}

func rlNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Func, reflect.Chan, reflect.Slice,
		reflect.Interface, reflect.UnsafePointer:
		return rv.IsNil()
	}
	return false
}

// rlExact reports a non-empty identifier without outer whitespace.
func rlExact(s string) bool {
	return s != "" && strings.TrimSpace(s) == s
}

// Attach wraps src and dst with rate limiting. ctx must be live, carry a
// deadline and hold the trusted authenticated inbound. Any rejection returns
// nil, ErrInvalid without reading src, sampling a clock or invoking callbacks.
// up and down are optional.
func Attach(ctx context.Context, b Binding, cmd protocol.RequestCommand, src buf.Reader, dst buf.Writer, up, down rw.Observe) (*Link, error) {
	// Copy handles by value first so later reassignment of b.Up/b.Down by the
	// caller cannot redirect this link; private state stays shared.
	if b.Up == nil || b.Down == nil {
		return nil, ErrInvalid
	}
	upL, downL := *b.Up, *b.Down

	var mode rw.Mode
	switch cmd {
	case protocol.RequestCommandTCP:
		mode = rw.Stream
	case protocol.RequestCommandUDP:
		mode = rw.Datagram
	default:
		return nil, ErrInvalid
	}
	if ctx == nil || ctx.Err() != nil {
		return nil, ErrInvalid
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, ErrInvalid
	}
	if rlNil(src) || rlNil(dst) {
		return nil, ErrInvalid
	}
	for _, s := range []string{b.Chain, b.Real, b.Generation, b.Tag, b.Email, b.User.Alias.Name, b.User.Subscription} {
		if !rlExact(s) {
			return nil, ErrInvalid
		}
	}
	if b.ID == (uuid.UUID{}) || b.User.Technical || b.User.Alias.Protocol != f.VLESS {
		return nil, ErrInvalid
	}

	in := session.InboundFromContext(ctx)
	if in == nil || in.Name != "vless" || in.CanSpliceCopy != 3 || in.Tag != b.Tag ||
		in.User == nil || in.User.Email != b.Email || rlNil(in.User.Account) {
		return nil, ErrInvalid
	}
	acc, ok := in.User.Account.(*vless.MemoryAccount)
	if !ok || acc == nil || acc.ID == nil || acc.ID.UUID() != b.ID || acc.Reverse != nil || acc.Flow != "" {
		return nil, ErrInvalid
	}

	upScope := f.Scope{Key: f.Key{Chain: b.Chain, Direction: f.Up}, Real: b.Real}
	downScope := f.Scope{Key: f.Key{Chain: b.Chain, Direction: f.Down}, Real: b.Real}
	if !upL.Matches(upScope, b.Generation, b.User) || !downL.Matches(downScope, b.Generation, b.User) {
		return nil, ErrInvalid
	}

	child, cancel := context.WithCancel(ctx)
	rd := newReader(child, src, &upL, b.User.Alias, mode, up)
	wr, err := rw.New(child, dst, &downL, b.User.Alias, mode, down)
	if err != nil {
		cancel()
		rd.stop()
		return nil, ErrInvalid
	}
	return &Link{Reader: rd, Writer: wr, life: &linkLife{cancel: cancel, rd: rd}}, nil
}
