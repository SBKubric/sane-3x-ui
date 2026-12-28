package coordinator

import (
	"math"
	"testing"
)

func TestOperationRevisionPreservesCanonicalBigint(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  int64
	}{
		{"1", 1},
		{"9007199254740993", 9007199254740993},
		{"9223372036854775807", math.MaxInt64},
	} {
		if got, ok := operationRevision(tc.input); !ok || got != tc.want {
			t.Errorf("operationRevision(%q) = %d, %t; want %d, true", tc.input, got, ok, tc.want)
		}
	}
	for _, s := range []string{"", "0", "-1", "+1", "01", " 1", "1\n", "1e1", "9223372036854775808"} {
		if _, ok := operationRevision(s); ok {
			t.Errorf("operationRevision accepted %q", s)
		}
	}
}
