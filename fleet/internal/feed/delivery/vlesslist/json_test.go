package vlesslist

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

const jsonTestMax = 4 << 20

func jsonTestHeader() feed.Header {
	return feed.Header{Usage: feed.Usage{UpBytes: "1", DownBytes: "2"}}
}

func jsonTestFormat(t *testing.T, entries ...string) (delivery.Formatted, error) {
	t.Helper()
	return jsonFormatter{}.Format(context.Background(), jsonTestHeader(), entries)
}

func jsonTestRefused(t *testing.T, got delivery.Formatted, err error) {
	t.Helper()
	if err != feed.ErrUnavailable {
		t.Fatalf("error = %v, want exact feed.ErrUnavailable", err)
	}
	if got != (delivery.Formatted{}) {
		t.Fatalf("partial result on refusal: body length %d", len(got.Body))
	}
}

func TestJSONSingleObject(t *testing.T) {
	got, err := jsonTestFormat(t, `{"a":1,"b":[true,null]}`)
	if err != nil {
		t.Fatal(err)
	}
	want := delivery.Formatted{
		Body:                 "{\n  \"a\": 1,\n  \"b\": [\n    true,\n    null\n  ]\n}",
		SubscriptionUserinfo: "upload=1; download=2; total=0; expire=0",
		ContentType:          "text/plain; charset=utf-8",
	}
	if got != want {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestJSONArrayKeepsOrder(t *testing.T) {
	got, err := jsonTestFormat(t, `{"b":1}`, `{"a":2}`)
	if err != nil {
		t.Fatal(err)
	}
	want := "[\n  {\n    \"b\": 1\n  },\n  {\n    \"a\": 2\n  }\n]"
	if got.Body != want {
		t.Fatalf("body = %q, want %q", got.Body, want)
	}
	if strings.HasSuffix(got.Body, "\n") {
		t.Fatal("trailing newline")
	}
}

func TestJSONHeaderUsesLegacyUserinfo(t *testing.T) {
	exp := time.Unix(1900000000, 0)
	h := feed.Header{QuotaBytes: "10", ExpiresAt: &exp, Usage: feed.Usage{UpBytes: "3", DownBytes: "4"}}
	got, err := jsonFormatter{}.Format(context.Background(), h, []string{`{"a":1}`})
	if err != nil {
		t.Fatal(err)
	}
	if want := "upload=3; download=4; total=10; expire=1900000000"; got.SubscriptionUserinfo != want {
		t.Fatalf("userinfo = %q, want %q", got.SubscriptionUserinfo, want)
	}
	wantInfo, ok := legacyUserinfo(h)
	if !ok || wantInfo != got.SubscriptionUserinfo {
		t.Fatal("userinfo differs from legacyUserinfo")
	}
}

func TestJSONInvalidHeaderRefused(t *testing.T) {
	for name, h := range map[string]feed.Header{
		"unknown usage":   {Usage: feed.Usage{UpBytes: "1", DownBytes: "2", Reason: "unknown"}},
		"pending":         {PendingDurationMs: "5", Usage: feed.Usage{UpBytes: "1", DownBytes: "2"}},
		"zero quota":      {QuotaBytes: "0", Usage: feed.Usage{UpBytes: "1", DownBytes: "2"}},
		"bad up":          {Usage: feed.Usage{UpBytes: "-1", DownBytes: "2"}},
		"missing down":    {Usage: feed.Usage{UpBytes: "1"}},
		"noncanonical up": {Usage: feed.Usage{UpBytes: "01", DownBytes: "2"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := jsonFormatter{}.Format(context.Background(), h, []string{`{"a":1}`})
			jsonTestRefused(t, got, err)
		})
	}
}

func TestJSONContextRefused(t *testing.T) {
	var nilCtx context.Context
	got, err := jsonFormatter{}.Format(nilCtx, jsonTestHeader(), []string{`{"a":1}`})
	jsonTestRefused(t, got, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err = jsonFormatter{}.Format(ctx, jsonTestHeader(), []string{`{"a":1}`})
	jsonTestRefused(t, got, err)
}

func TestJSONEmptyListRefused(t *testing.T) {
	got, err := jsonFormatter{}.Format(context.Background(), jsonTestHeader(), nil)
	jsonTestRefused(t, got, err)
	got, err = jsonFormatter{}.Format(context.Background(), jsonTestHeader(), []string{})
	jsonTestRefused(t, got, err)
}

func TestJSONLosslessNumbersAndEscapes(t *testing.T) {
	got, err := jsonTestFormat(t, `{"n":12345678901234567890123,"f":1.0E+2,"z":-0,"k\u00e9":"\u0041\/"}`)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"n\": 12345678901234567890123,\n  \"f\": 1.0E+2,\n  \"z\": -0,\n  \"k\\u00e9\": \"\\u0041\\/\"\n}"
	if got.Body != want {
		t.Fatalf("body = %q, want %q", got.Body, want)
	}
}

func TestJSONMalformedEntriesRefused(t *testing.T) {
	for name, entry := range map[string]string{
		"empty":                      ``,
		"whitespace":                 " \n",
		"empty object":               `{}`,
		"array":                      `[{"a":1}]`,
		"string":                     `"x"`,
		"number":                     `1`,
		"null":                       `null`,
		"link":                       `vless://example`,
		"truncated":                  `{"a":1`,
		"bad token":                  `{"a":tru}`,
		"trailing comma":             `{"a":1,}`,
		"trailing garbage":           `{"a":1}x`,
		"trailing data":              `{"a":1} {"b":2}`,
		"trailing comma x":           `{"a":1},`,
		"invalid utf8":               "{\"a\":\"\xff\"}",
		"invalid escape":             `{"a":"\x"}`,
		"lone surrogate":             `{"a":"\ud800"}`,
		"isolated low surrogate":     `{"a":"\udc00"}`,
		"high then non-low":          `{"a":"\ud800\u0041"}`,
		"high then high":             `{"a":"\ud800\ud800"}`,
		"reversed pair":              `{"a":"\udc00\ud800"}`,
		"high then literal":          `{"a":"\ud800x"}`,
		"key lone high":              `{"\ud800":1}`,
		"key isolated low":           `{"\udc00":1}`,
		"key bad pair":               `{"\ud800\u0041":1}`,
		"nested key isolated low":    `{"x":{"\udc00":1}}`,
		"escaped backslash then bad": `{"a":"\\\ud800"}`,
		"control char":               "{\"a\":\"\n\"}",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := jsonTestFormat(t, entry)
			jsonTestRefused(t, got, err)
		})
	}
}

func TestJSONValidSurrogateEscapesAccepted(t *testing.T) {
	for name, tc := range map[string]struct{ in, body string }{
		"valid pair value": {
			`{"a":"\ud83d\ude00"}`,
			"{\n  \"a\": \"\\ud83d\\ude00\"\n}",
		},
		"valid pair key": {
			`{"\ud83d\ude00":1}`,
			"{\n  \"\\ud83d\\ude00\": 1\n}",
		},
		"uppercase pair": {
			`{"a":"\uD83D\uDE00"}`,
			"{\n  \"a\": \"\\uD83D\\uDE00\"\n}",
		},
		"escaped backslash then uD800 text": {
			`{"a":"\\uD800"}`,
			"{\n  \"a\": \"\\\\uD800\"\n}",
		},
		"escaped backslash then ud800 key": {
			`{"\\ud800":1}`,
			"{\n  \"\\\\ud800\": 1\n}",
		},
		"double backslash then uD800 text": {
			`{"a":"\\\\uD800"}`,
			"{\n  \"a\": \"\\\\\\\\uD800\"\n}",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := jsonTestFormat(t, tc.in)
			if err != nil {
				t.Fatalf("valid input refused: %v", err)
			}
			if got.Body != tc.body {
				t.Fatalf("body = %q, want %q", got.Body, tc.body)
			}
		})
	}
}

func TestJSONHTMLEscapeExpansionOutputBound(t *testing.T) {
	// Each of <, > and & would expand to six bytes (\u003c) if HTML-escaped.
	// The input stays below the limit, so only the output bound can refuse it.
	for _, ch := range []string{"<", ">", "&"} {
		in := `{"a":"` + strings.Repeat(ch, jsonTestMax/4) + `"}`
		if len(in) >= jsonTestMax {
			t.Fatalf("bad fixture: input %d not below limit", len(in))
		}
		if expanded := len(in) + (jsonTestMax/4)*5; expanded <= jsonTestMax {
			t.Fatalf("bad fixture: expansion %d not over limit", expanded)
		}
		got, err := jsonTestFormat(t, in)
		jsonTestRefused(t, got, err)
	}
}

func TestJSONDuplicateKeysRefused(t *testing.T) {
	for name, entry := range map[string]string{
		"top":            `{"a":1,"a":2}`,
		"nested":         `{"x":{"a":1,"a":2}}`,
		"in array":       `{"x":[{"a":1,"a":2}]}`,
		"escaped":        `{"a":1,"\u0061":2}`,
		"escaped nested": `{"x":{"\u00e9":1,"é":2}}`,
		"slash escape":   `{"a/b":1,"a\/b":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := jsonTestFormat(t, entry)
			jsonTestRefused(t, got, err)
		})
	}
	// The same key in different objects is not a duplicate.
	if _, err := jsonTestFormat(t, `{"a":{"a":1},"b":{"a":2}}`); err != nil {
		t.Fatalf("distinct scopes refused: %v", err)
	}
}

func jsonTestNested(levels int) string {
	return strings.Repeat(`{"a":`, levels-1) + `{"a":1}` + strings.Repeat("}", levels-1)
}

func TestJSONNestingLimit(t *testing.T) {
	if _, err := jsonTestFormat(t, jsonTestNested(64)); err != nil {
		t.Fatalf("64 levels refused: %v", err)
	}
	got, err := jsonTestFormat(t, jsonTestNested(65))
	jsonTestRefused(t, got, err)
	got, err = jsonTestFormat(t, jsonTestNested(100000))
	jsonTestRefused(t, got, err)
}

func TestJSONMalformedSecondNoPartial(t *testing.T) {
	got, err := jsonTestFormat(t, `{"a":1}`, `{"b":`)
	jsonTestRefused(t, got, err)
	got, err = jsonTestFormat(t, `{"a":1}`, `{"b":2}`, `vless://x`)
	jsonTestRefused(t, got, err)
	got, err = jsonTestFormat(t, `{"a":1}`, `{"a":1,"a":2}`)
	jsonTestRefused(t, got, err)
}

func TestJSONInputBound(t *testing.T) {
	big := `{"a":"` + strings.Repeat("x", jsonTestMax) + `"}`
	got, err := jsonTestFormat(t, big)
	jsonTestRefused(t, got, err)

	// Combined input over the limit is refused although each entry is small.
	half := `{"a":"` + strings.Repeat("x", jsonTestMax/2) + `"}`
	got, err = jsonTestFormat(t, half, half, half)
	jsonTestRefused(t, got, err)
}

func TestJSONOutputBound(t *testing.T) {
	// Single object: indented form is 13 bytes longer than the payload.
	single := func(n int) (in, want string) {
		p := strings.Repeat("x", n)
		return `{"a":"` + p + `"}`, "{\n  \"a\": \"" + p + "\"\n}"
	}
	in, want := single(jsonTestMax - 13)
	if len(in) >= jsonTestMax || len(want) != jsonTestMax {
		t.Fatalf("bad exact fixture: in=%d want=%d", len(in), len(want))
	}
	got, err := jsonTestFormat(t, in)
	if err != nil {
		t.Fatalf("exact limit refused: %v", err)
	}
	if got.Body != want {
		t.Fatalf("exact limit body mismatch: len %d, want %d", len(got.Body), len(want))
	}

	in, want = single(jsonTestMax - 12)
	if len(in) >= jsonTestMax || len(want) != jsonTestMax+1 {
		t.Fatalf("bad over fixture: in=%d want=%d", len(in), len(want))
	}
	got, err = jsonTestFormat(t, in)
	jsonTestRefused(t, got, err)

	// Two objects: each input is small and the total input is below the limit,
	// but array indentation pushes the output over it.
	pair := func(n int) (a, b, want string) {
		p := strings.Repeat("y", n)
		a = `{"a":"` + p + `"}`
		obj := "  {\n    \"a\": \"" + p + "\"\n  }"
		return a, a, "[\n" + obj + ",\n" + obj + "\n]"
	}
	a, b, want := pair(jsonTestMax/2 - 22)
	if len(a)+len(b) >= jsonTestMax || len(want) != jsonTestMax {
		t.Fatalf("bad pair exact fixture: in=%d want=%d", len(a)+len(b), len(want))
	}
	got, err = jsonTestFormat(t, a, b)
	if err != nil {
		t.Fatalf("pair exact limit refused: %v", err)
	}
	if got.Body != want {
		t.Fatalf("pair exact body mismatch: len %d, want %d", len(got.Body), len(want))
	}

	a, b, want = pair(jsonTestMax/2 - 21)
	if len(a)+len(b) >= jsonTestMax || len(want) != jsonTestMax+2 {
		t.Fatalf("bad pair over fixture: in=%d want=%d", len(a)+len(b), len(want))
	}
	got, err = jsonTestFormat(t, a, b)
	jsonTestRefused(t, got, err)
}

func TestJSONNoRawDiagnostics(t *testing.T) {
	const marker = "SYNTHETIC-MARKER-9f3"
	for _, entry := range []string{
		`{"a":"` + marker + `",`,
		`{"` + marker + `":1,"` + marker + `":2}`,
		`vless://` + marker,
		`["` + marker + `"]`,
	} {
		got, err := jsonTestFormat(t, entry)
		jsonTestRefused(t, got, err)
		if errors.Unwrap(err) != nil || strings.Contains(err.Error(), marker) {
			t.Fatalf("diagnostic leaks input: %v", err)
		}
	}
}
