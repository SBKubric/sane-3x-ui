package ratebucket

import (
	"math/big"
	"math/bits"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
)

// rbAdmitBillion is the number of fractional units (billionths) per byte. A
// rate in bytes/second times elapsed nanoseconds is exactly in billionths.
const rbAdmitBillion = 1_000_000_000

// rbAdmitPositive reports whether the limit is a shaped, non-zero rate.
func rbAdmitPositive(x g.Limit) bool {
	return !x.Unshaped && x.Bps.Cmp(f.Bytes(0)) != 0
}

// rbAdmitSaturate fills the bucket to its burst and discards any fraction.
func (b *bucket) rbAdmitSaturate() {
	b.tokens = b.burst
	b.fraction = 0
}

// refill accrues credit up to ns under the bucket's current limit.
// The mutex must be held. Time never regresses; ns <= b.at is a no-op.
func (b *bucket) refill(ns uint64) {
	if ns <= b.at {
		return
	}
	dt := ns - b.at
	b.at = ns
	if !rbAdmitPositive(b.limit) {
		b.tokens, b.fraction = 0, 0
		return
	}
	if r, ok := b.limit.Bps.Uint64(); ok {
		b.rbAdmitRefill64(r, dt)
		return
	}
	b.rbAdmitRefillBig(dt)
}

// rbAdmitRefill64 is the exact 128-bit path for rates representable in uint64.
func (b *bucket) rbAdmitRefill64(r, dt uint64) {
	hi, lo := bits.Mul64(r, dt)
	th, tl := bits.Mul64(b.tokens, rbAdmitBillion)
	var c uint64
	tl, c = bits.Add64(tl, b.fraction, 0)
	th += c // th < 1e9, cannot overflow
	lo, c = bits.Add64(lo, tl, 0)
	var over uint64
	hi, over = bits.Add64(hi, th, c)
	if over != 0 {
		b.rbAdmitSaturate()
		return
	}
	ch, cl := bits.Mul64(b.burst, rbAdmitBillion)
	if hi > ch || (hi == ch && lo >= cl) {
		b.rbAdmitSaturate()
		return
	}
	// Here sum < cap < 2^64*1e9, so hi < 1e9 and Div64 cannot panic.
	q, rem := bits.Div64(hi, lo, rbAdmitBillion)
	b.tokens, b.fraction = q, rem
}

// rbAdmitRefillBig is the exact fallback for rates wider than uint64.
func (b *bucket) rbAdmitRefillBig(dt uint64) {
	rate, ok := new(big.Int).SetString(b.limit.Bps.String(), 10)
	if !ok || rate.Sign() <= 0 {
		b.tokens, b.fraction = 0, 0
		return
	}
	bill := new(big.Int).SetUint64(rbAdmitBillion)
	sum := new(big.Int).Mul(rate, new(big.Int).SetUint64(dt))
	cur := new(big.Int).Mul(new(big.Int).SetUint64(b.tokens), bill)
	cur.Add(cur, new(big.Int).SetUint64(b.fraction))
	sum.Add(sum, cur)
	capU := new(big.Int).Mul(new(big.Int).SetUint64(b.burst), bill)
	if sum.Cmp(capU) >= 0 {
		b.rbAdmitSaturate()
		return
	}
	q, rem := new(big.Int).DivMod(sum, bill, new(big.Int))
	b.tokens, b.fraction = q.Uint64(), rem.Uint64()
}

// retime refills at the old rate, then installs next. Credit is preserved only
// across positive shaped -> positive shaped transitions.
func (b *bucket) retime(next g.Limit, ns uint64) {
	b.refill(ns)
	keep := rbAdmitPositive(b.limit) && rbAdmitPositive(next)
	b.limit = g.Limit{Unshaped: next.Unshaped, Bps: next.Bps}
	if !keep {
		b.tokens, b.fraction = 0, 0
	}
}

// rbAdmitCore performs one admission. all selects all-or-nothing.
func (l *Limiter) rbAdmitCore(alias f.Alias, requested uint64, all bool) (uint64, error) {
	if l == nil || l.s == nil || requested == 0 {
		return 0, ErrInvalid
	}
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.aliases[alias]
	if !ok || b == nil {
		return 0, ErrInvalid
	}
	ns, ok := s.sample()
	if !ok {
		return 0, ErrUnverified
	}
	s.lastNS = ns
	b.refill(ns)
	if b.limit.Unshaped {
		return requested, nil
	}
	if !rbAdmitPositive(b.limit) {
		return 0, nil
	}
	grant := requested
	if b.tokens < grant {
		if all {
			return 0, nil
		}
		grant = b.tokens
	}
	b.tokens -= grant
	return grant, nil
}

// Admit returns the prefix of requested that may be sent now.
//
// Admit only serializes access to the limiter state under its mutex. It never
// waits for credit to accrue: when credit is short it returns the smaller
// grant (possibly zero) immediately. The caller owns any queuing and any timed
// retry of the remainder.
//
// Credit consumed by a grant is not refunded if the subsequent send fails.
//
// The limiter does not account for demand. Offered bytes must be tracked
// externally, and a hard-zero limit (which always grants 0) still requires the
// caller to observe the bytes it offered.
func (l *Limiter) Admit(alias f.Alias, requested uint64) (uint64, error) {
	return l.rbAdmitCore(alias, requested, false)
}

// AdmitAll admits the whole request or none of it, consuming no credit on
// refusal.
//
// Like Admit, it only serializes state and never waits for credit; the caller
// owns queuing and timed retry. Credit consumed by an admission is not
// refunded if the send fails, and demand accounting remains external (a
// hard-zero limit still requires the caller to observe offered bytes).
//
// All-or-nothing has a consequence for oversized requests: if requested
// exceeds the configured protocol burst, the bucket can never hold enough
// credit, so AdmitAll will refuse it forever while the limit is shaped. Only
// an unshaped limit admits such a datagram.
func (l *Limiter) AdmitAll(alias f.Alias, requested uint64) (bool, error) {
	n, err := l.rbAdmitCore(alias, requested, true)
	return err == nil && n == requested, err
}
