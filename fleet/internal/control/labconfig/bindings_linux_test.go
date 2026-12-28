//go:build linux && !android

package labconfig_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/labconfig"
)

func TestLoadRejectsInvalidBindings(t *testing.T) {
	f := newFixture(t)
	object := bindingJSON(f.binding)
	array := func(items ...string) string { return "[" + strings.Join(items, ",") + "]" }
	appendField := func(field string) string { return strings.TrimSuffix(object, "}") + "," + field + "}" }
	otherNode := strings.Replace(object, nodeID, "10000000-0000-4000-8000-000000000033", 1)
	otherFingerprint := strings.Replace(object, f.binding.Fingerprint, strings.Repeat("d", 64), 1)
	for _, tc := range []struct{ name, input string }{
		{"absent array", "null"},
		{"empty array", "[]"},
		{"object instead of array", object},
		{"null entry", array("null")},
		{"nested array", array(array(object))},
		{"malformed JSON", array(object + ",")},
		{"trailing value", array(object) + ` {"canary":"private"}`},
		{"trailing garbage", array(object) + ` canary`},
		{"unknown field", array(appendField(`"canary":"private"`))},
		{"case variant field", array(strings.Replace(object, `"nodeId"`, `"NodeId"`, 1))},
		{"duplicate field", array(appendField(`"generation":"7"`))},
		{"escaped duplicate field", array(appendField(`"generatio\u006e":"7"`))},
		{"missing field", array(strings.Replace(object, `,"generation":"7"`, "", 1))},
		{"non-string field", array(strings.Replace(object, `"7"`, `7`, 1))},
		{"null field", array(strings.Replace(object, `"7"`, `null`, 1))},
		{"empty field", array(strings.Replace(object, `"7"`, `""`, 1))},
		{"uppercase UUID", array(strings.Replace(object, nodeID, "10000000-0000-4000-8000-00000000000A", 1))},
		{"UUID version zero", array(strings.Replace(object, nodeID, "10000000-0000-0000-8000-000000000001", 1))},
		{"incarnation variant", array(strings.Replace(object, incarnation, "10000000-0000-4000-7000-000000000002", 1))},
		{"short fingerprint", array(strings.Replace(object, f.binding.Fingerprint, strings.Repeat("a", 63), 1))},
		{"non-hex fingerprint", array(strings.Replace(object, f.binding.Fingerprint, strings.Repeat("a", 63)+"g", 1))},
		{"uppercase fingerprint", array(strings.Replace(object, f.binding.Fingerprint, strings.Repeat("C", 64), 1))},
		{"leading zero in generation", array(strings.Replace(object, `"7"`, `"07"`, 1))},
		{"sign in generation", array(strings.Replace(object, `"7"`, `"-1"`, 1))},
		{"whitespace in generation", array(strings.Replace(object, `"7"`, `" 7"`, 1))},
		{"duplicate node", array(object, otherFingerprint)},
		{"duplicate fingerprint", array(object, otherNode)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := f.write(t)
			write(t, dir, "bindings.json", []byte(tc.input))
			reject(t, dir, "invalid lab bindings")
		})
	}
}

func TestLoadBindingsCountBoundary(t *testing.T) {
	f := newFixture(t)
	dir := f.write(t)
	var items []string
	var expected []enrollment.Identity
	for n := 0; n < 129; n++ {
		i := f.binding
		i.NodeID = fmt.Sprintf("20000000-0000-4000-8000-%012x", n)
		i.Fingerprint = fmt.Sprintf("%064x", n)
		i.Generation = "0"
		if n == 1 {
			// C0 decimal strings are not limited to machine integers.
			i.Generation = "18446744073709551616"
		}
		expected = append(expected, i)
		items = append(items, bindingJSON(i))
	}
	write(t, dir, "bindings.json", []byte("["+strings.Join(items[:128], ",")+"]"))
	got, err := labconfig.Load(dir)
	if err != nil {
		t.Fatalf("128 bindings refused: %v", err)
	}
	if !slices.Equal(got.Bindings, expected[:128]) {
		t.Fatal("loader did not preserve the full ordered binding set")
	}
	write(t, dir, "bindings.json", []byte("["+strings.Join(items, ",")+"]"))
	reject(t, dir, "invalid lab bindings")
}
