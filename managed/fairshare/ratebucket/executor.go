package ratebucket

import (
	"context"

	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
)

var _ g.Executor = (*Limiter)(nil)

// rbExecSame reports exact equality of two commands.
func rbExecSame(a, b g.Command) bool {
	return a.Scope == b.Scope && a.Generation == b.Generation && a.EndNS == b.EndNS &&
		a.Key == b.Key && equalLimit(a.Before, b.Before) && equalLimit(a.After, b.After)
}

// rbExecLookup validates a command and returns its bucket (mutex held).
func (s *state) rbExecLookup(cmd g.Command) *bucket {
	if cmd.Scope != s.scope || cmd.Generation != s.generation || cmd.EndNS == 0 {
		return nil
	}
	if !validLimit(cmd.Before) || !validLimit(cmd.After) || equalLimit(cmd.Before, cmd.After) {
		return nil
	}
	return s.cells[cmd.Key]
}

// rbExecReadback reports the stored proof for cmd against the actual limit
// (mutex held, no mutation).
func (b *bucket) rbExecReadback(cmd g.Command) (g.Evidence, error) {
	if !rbExecSame(b.last.Command, cmd) {
		return g.Evidence{}, ErrUnverified
	}
	switch {
	case b.last.State == c.Confirmed && equalLimit(b.limit, cmd.After):
		return g.Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: b.last.EffectiveNS}, nil
	case b.last.State == c.Rejected && b.last.EffectiveNS == 0 && equalLimit(b.limit, cmd.Before):
		return g.Evidence{Command: cmd, State: c.Rejected}, nil
	}
	return g.Evidence{}, ErrUnverified
}

// Inspect reports the exact last proof of the command's bucket; it never
// reads the clock, changes state or writes.
func (l *Limiter) Inspect(ctx context.Context, cmd g.Command) (g.Evidence, error) {
	if ctx == nil || l == nil || l.s == nil {
		return g.Evidence{}, ErrInvalid
	}
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return g.Evidence{}, ErrUnverified
	}
	b := s.rbExecLookup(cmd)
	if b == nil {
		return g.Evidence{}, ErrUnverified
	}
	return b.rbExecReadback(cmd)
}

// Apply performs an exact compare-and-set of one cell's limit.
func (l *Limiter) Apply(ctx context.Context, cmd g.Command) (g.Evidence, error) {
	if ctx == nil || l == nil || l.s == nil {
		return g.Evidence{}, ErrInvalid
	}
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.rbExecLookup(cmd)
	if b == nil {
		return g.Evidence{}, ErrUnverified
	}
	// Exact replay of the last command: same readback, no clock or credit change.
	if rbExecSame(b.last.Command, cmd) {
		if ctx.Err() != nil {
			return g.Evidence{}, ErrUnverified
		}
		return b.rbExecReadback(cmd)
	}
	if cmd.EndNS <= b.last.Command.EndNS || cmd.EndNS < s.highEnd {
		return g.Evidence{}, ErrUnverified
	}
	if !equalLimit(b.limit, cmd.Before) {
		return g.Evidence{}, ErrUnverified
	}
	refuse := func() {
		b.last = g.Evidence{Command: cmd, State: c.Rejected}
		s.highEnd = cmd.EndNS
	}
	if ctx.Err() != nil {
		refuse()
		return g.Evidence{}, ErrUnverified
	}
	ns, ok := s.sample()
	if ctx.Err() != nil {
		refuse()
		return g.Evidence{}, ErrUnverified
	}
	if !ok || ns < cmd.EndNS {
		refuse()
		return g.Evidence{Command: cmd, State: c.Rejected}, nil
	}
	s.lastNS = ns
	s.highEnd = cmd.EndNS
	b.retime(cmd.After, ns)
	if !equalLimit(b.limit, cmd.After) {
		return g.Evidence{}, ErrUnverified
	}
	b.last = g.Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: ns}
	if ctx.Err() != nil {
		return g.Evidence{}, ErrUnverified
	}
	return g.Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: ns}, nil
}
