package fairshare

import (
	"errors"
	"math/big"
	"math/bits"
)

// Amount is an exact nonnegative number of bytes or bytes per second, as
// specified by its field. The zero value is zero. Compare values with Cmp.
// Amount is immutable and is safe to copy between goroutines.
type Amount struct {
	small uint64
	large *big.Int // immutable; only used for values greater than MaxUint64
}

// Bytes constructs an Amount from a machine-sized byte count or rate.
func Bytes(n uint64) Amount { return Amount{small: n} }

// ParseAmount parses decimal digits without rounding. Signs, fractions and
// exponents are not valid input.
func ParseAmount(s string) (Amount, error) {
	if len(s) == 0 {
		return Amount{}, errAmount
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return Amount{}, errAmount
		}
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return Amount{}, errAmount
	}
	return amountFromBig(n), nil
}

var errAmount = errors.New("fairshare: expected nonnegative decimal integer")

// String returns the exact decimal representation of an Amount.
func (a Amount) String() string {
	var scratch big.Int
	return a.big(&scratch).String()
}

// Uint64 returns the exact machine-sized count and true when representable,
// or zero and false otherwise.
func (a Amount) Uint64() (uint64, bool) { return a.small, a.large == nil }

// Cmp returns -1, 0, or +1 according to whether a is less than, equal to, or
// greater than b.
func (a Amount) Cmp(b Amount) int {
	if a.large == nil && b.large == nil {
		switch {
		case a.small < b.small:
			return -1
		case a.small > b.small:
			return 1
		default:
			return 0
		}
	}
	var x, y big.Int
	return a.big(&x).Cmp(b.big(&y))
}

func amountFromBig(n *big.Int) Amount {
	if n.IsUint64() {
		return Bytes(n.Uint64())
	}
	return Amount{large: n}
}

func (a Amount) big(scratch *big.Int) *big.Int {
	if a.large != nil {
		return a.large
	}
	return scratch.SetUint64(a.small)
}

func (a Amount) isZero() bool { return a.large == nil && a.small == 0 }

func (a Amount) add(b Amount) Amount {
	if a.large == nil && b.large == nil {
		if sum, carry := bits.Add64(a.small, b.small, 0); carry == 0 {
			return Bytes(sum)
		}
	}
	var x, y big.Int
	return amountFromBig(new(big.Int).Add(a.big(&x), b.big(&y)))
}

// sub requires a >= b.
func (a Amount) sub(b Amount) Amount {
	if a.large == nil && b.large == nil {
		return Bytes(a.small - b.small)
	}
	var x, y big.Int
	return amountFromBig(new(big.Int).Sub(a.big(&x), b.big(&y)))
}

func (a Amount) mul(n uint64) Amount {
	if a.large == nil {
		if high, low := bits.Mul64(a.small, n); high == 0 {
			return Bytes(low)
		}
	}
	var x, y big.Int
	return amountFromBig(new(big.Int).Mul(a.big(&x), y.SetUint64(n)))
}

// divmod requires n > 0.
func (a Amount) divmod(n uint64) (Amount, uint64) {
	if a.large == nil {
		return Bytes(a.small / n), a.small % n
	}
	var divisor, remainder big.Int
	quotient, _ := new(big.Int).QuoRem(a.large, divisor.SetUint64(n), &remainder)
	return amountFromBig(quotient), remainder.Uint64()
}
