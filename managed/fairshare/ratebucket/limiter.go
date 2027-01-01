// Package ratebucket provides shared, non-blocking byte-rate admission for one
// verified scope. It is not a finite quota, identity or kernel enforcement.
package ratebucket

import (
	"errors"
	"slices"
	"strings"
	"sync"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
)

var (
	// ErrInvalid reports invalid input or an unusable receiver.
	ErrInvalid = errors.New("ratebucket: invalid")
	// ErrUnverified reports that state or time could not be verified.
	ErrUnverified = errors.New("ratebucket: unverified")
)

// Limiter wraps a pointer to private state so accidental value copies share
// the mutex and all state. The zero Limiter is invalid.
type Limiter struct{ s *state }

type state struct {
	mu         sync.Mutex
	scope      f.Scope
	generation string
	now        func() uint64
	lastNS     uint64
	highEnd    uint64
	aliases    map[f.Alias]*bucket
	cells      map[g.Key]*bucket
}

// bucket holds credit as tokens bytes plus fraction billionths of a byte.
type bucket struct {
	limit    g.Limit
	burst    uint64
	at       uint64
	tokens   uint64
	fraction uint64
	last     g.Evidence
}

// validLimit: unshaped requires zero Bps; shaped zero means hard block.
func validLimit(x g.Limit) bool {
	if x.Unshaped {
		return x.Bps.Cmp(f.Bytes(0)) == 0
	}
	return true
}

func equalLimit(a, b g.Limit) bool {
	return validLimit(a) && validLimit(b) && a.Unshaped == b.Unshaped && a.Bps.Cmp(b.Bps) == 0
}

// sample invokes the trusted clock once. The mutex must be held. It does not
// update lastNS; the caller does.
func (s *state) sample() (uint64, bool) {
	ns, ok := rbCoreSample(s.now)
	if !ok || ns < s.lastNS {
		return 0, false
	}
	return ns, true
}

// rbCoreSample calls now once, reporting false if it panics. It is the only
// place that recovers from a clock panic.
func rbCoreSample(now func() uint64) (ns uint64, ok bool) {
	defer func() {
		if recover() != nil {
			ns, ok = 0, false
		}
	}()
	return now(), true
}

// New builds a Limiter for one scope and generation. burstBytes is the total
// burst per subscription (not per protocol or per limiter), split evenly across
// its configured protocols. Each protocol bucket gets only its share, so
// burstBytes may need to be large enough that every active protocol's share
// fits a full datagram; otherwise a full datagram may never be admitted.
func New(cfg f.DirectionConfig, generation string, initial []g.Cell, burstBytes uint64, now func() uint64) (*Limiter, error) {
	if strings.TrimSpace(generation) == "" || now == nil || burstBytes == 0 {
		return nil, ErrInvalid
	}
	cfg.Bindings = slices.Clone(cfg.Bindings)
	if _, err := f.New([]f.DirectionConfig{cfg}); err != nil {
		return nil, ErrInvalid
	}

	// Canonical roster: distinct user (subscription, protocol) pairs.
	seen := map[g.Key]bool{}
	perSub := map[string]uint64{}
	var keys []g.Key
	for _, b := range cfg.Bindings {
		if b.Technical {
			continue
		}
		k := g.Key{Subscription: b.Subscription, Protocol: b.Alias.Protocol}
		if seen[k] {
			continue
		}
		seen[k] = true
		keys = append(keys, k)
		perSub[k.Subscription]++
	}
	if len(keys) == 0 || len(keys) != len(initial) {
		return nil, ErrInvalid
	}
	slices.SortFunc(keys, func(a, b g.Key) int {
		if c := strings.Compare(a.Subscription, b.Subscription); c != 0 {
			return c
		}
		return strings.Compare(string(a.Protocol), string(b.Protocol))
	})
	for _, n := range perSub {
		if burstBytes < n {
			return nil, ErrInvalid
		}
	}
	for i, cell := range initial {
		if cell.Key != keys[i] || !validLimit(cell.Limit) {
			return nil, ErrInvalid
		}
	}

	ns, ok := rbCoreSample(now)
	if !ok {
		return nil, ErrUnverified
	}

	st := &state{
		scope:      cfg.Scope,
		generation: generation,
		now:        now,
		lastNS:     ns,
		aliases:    make(map[f.Alias]*bucket, len(cfg.Bindings)),
		cells:      make(map[g.Key]*bucket, len(keys)),
	}
	// keys are sorted, so each subscription's protocols are contiguous and ascending.
	for i := 0; i < len(keys); {
		j := i
		for j < len(keys) && keys[j].Subscription == keys[i].Subscription {
			j++
		}
		n := uint64(j - i)
		base, rem := burstBytes/n, burstBytes%n
		for p := i; p < j; p++ {
			share := base
			if uint64(p-i) < rem {
				share++
			}
			st.cells[keys[p]] = &bucket{limit: initial[p].Limit, burst: share, at: ns}
		}
		i = j
	}
	for _, b := range cfg.Bindings {
		if b.Technical {
			continue
		}
		st.aliases[b.Alias] = st.cells[g.Key{Subscription: b.Subscription, Protocol: b.Alias.Protocol}]
	}
	return &Limiter{s: st}, nil
}
