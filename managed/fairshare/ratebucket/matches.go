package ratebucket

import (
	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
)

// Matches reports whether l was built for exactly this scope (chain, direction
// and real) and generation, and whether b is a non-technical binding whose
// alias and canonical subscription resolve to the same bucket. Comparison is
// exact; nothing is normalized.
//
// It reads only the fields that are immutable after New, takes no lock, never
// samples the clock and never touches credit, so it is safe for concurrent use,
// including from within the limiter's own clock. Nil, zero, unknown and
// technical inputs report false.
func (l *Limiter) Matches(scope f.Scope, generation string, b f.Binding) bool {
	if l == nil || l.s == nil {
		return false
	}
	s := l.s
	if scope != s.scope || generation == "" || generation != s.generation {
		return false
	}
	if b.Technical || b.Subscription == "" || b.Alias.Protocol == "" || b.Alias.Name == "" {
		return false
	}
	byAlias := s.aliases[b.Alias]
	byCell := s.cells[g.Key{Subscription: b.Subscription, Protocol: b.Alias.Protocol}]
	return byAlias != nil && byAlias == byCell
}
