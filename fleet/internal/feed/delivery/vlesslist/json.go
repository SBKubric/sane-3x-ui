package vlesslist

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

const (
	jsonMaxBytes = 4 << 20
	jsonMaxDepth = 64
)

// NewJSON makes an unmounted delivery handler that frames already prepared,
// trusted VLESS JSON config objects (one per entry) as the legacy GetJson
// document. It does not convert, construct or authorize anything; trust and
// authorization are upstream and never derived from the JSON.
func NewJSON(c delivery.Config) http.Handler {
	c.Formatter = jsonFormatter{}
	return delivery.New(c)
}

type jsonFormatter struct{}

func (jsonFormatter) Format(ctx context.Context, header feed.Header, entries []string) (delivery.Formatted, error) {
	fail := func() (delivery.Formatted, error) { return delivery.Formatted{}, feed.ErrUnavailable }
	if ctx == nil || ctx.Err() != nil || len(entries) == 0 {
		return fail()
	}
	userinfo, ok := legacyUserinfo(header)
	if !ok {
		return fail()
	}

	// Early cheap input bound before any parsing.
	total := 0
	for _, e := range entries {
		if len(e) == 0 || len(e) > jsonMaxBytes {
			return fail()
		}
		total += len(e)
		if total > jsonMaxBytes {
			return fail()
		}
	}

	// Predicted output length of the framed document, kept bounded.
	predicted := 0
	if len(entries) > 1 {
		predicted = 4 // "[\n" and "\n]"
	}
	raws := make([]json.RawMessage, 0, len(entries))
	for i, e := range entries {
		if ctx.Err() != nil || !validJSONObject(e) {
			return fail()
		}
		n, lines, ok := indentedSize(e, jsonMaxBytes)
		if !ok {
			return fail()
		}
		if len(entries) > 1 {
			n += 2 + 2*lines // array element indent on every line
			if i > 0 {
				n += 2 // ",\n"
			}
		}
		predicted += n
		if predicted > jsonMaxBytes {
			return fail()
		}
		raws = append(raws, json.RawMessage(e))
	}
	if ctx.Err() != nil {
		return fail()
	}

	var v any = raws[0]
	if len(raws) > 1 {
		v = raws
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil || len(out) == 0 || len(out) > jsonMaxBytes || ctx.Err() != nil {
		return fail()
	}
	return delivery.Formatted{Body: string(out), SubscriptionUserinfo: userinfo, ContentType: "text/plain; charset=utf-8"}, nil
}

// validJSONObject checks one nonempty, duplicate-free, bounded-depth JSON
// object with no trailing data. Numbers are never decoded into floats.
func validJSONObject(s string) bool {
	if !utf8.ValidString(s) || !json.Valid([]byte(s)) {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()

	type frame struct {
		object    bool
		expectKey bool
		keys      map[string]struct{}
	}
	var stack []frame
	members := 0 // members of the top-level object
	for first := true; ; first = false {
		tok, err := dec.Token()
		if err != nil {
			return false // includes premature EOF
		}
		if first {
			if d, ok := tok.(json.Delim); !ok || d != '{' {
				return false
			}
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				if len(stack) >= jsonMaxDepth {
					return false
				}
				stack = append(stack, frame{object: d == '{', expectKey: d == '{', keys: map[string]struct{}{}})
				continue
			default: // '}' or ']'
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					if members == 0 {
						return false
					}
					_, err := dec.Token()
					return err == io.EOF
				}
				if top := &stack[len(stack)-1]; top.object {
					top.expectKey = true
				}
				continue
			}
		}
		top := &stack[len(stack)-1]
		if top.object && top.expectKey {
			k, ok := tok.(string)
			if !ok {
				return false
			}
			if _, dup := top.keys[k]; dup {
				return false
			}
			top.keys[k] = struct{}{}
			top.expectKey = false
			if len(stack) == 1 {
				members++
			}
			continue
		}
		if top.object {
			top.expectKey = true
		}
	}
}

// scanString scans the JSON string starting at the opening quote s[start].
// It returns the index of the closing quote and the encoded length the legacy
// MarshalIndent will emit for it: raw <, > and & become \u003c-style escapes
// (+5 bytes each) and raw U+2028/U+2029 become \u2028/\u2029 (+3 bytes each);
// already escaped literals are unchanged. It fails on unterminated strings and
// on unpaired UTF-16 surrogate escapes. Escaped backslashes are skipped as
// pairs so "\\ud800" is literal text.
func scanString(s string, start int) (end, size int, ok bool) {
	hex4 := func(p int) (rune, bool) {
		if p+4 > len(s) {
			return 0, false
		}
		var r rune
		for _, c := range []byte(s[p : p+4]) {
			switch {
			case c >= '0' && c <= '9':
				r = r<<4 | rune(c-'0')
			case c >= 'a' && c <= 'f':
				r = r<<4 | rune(c-'a'+10)
			case c >= 'A' && c <= 'F':
				r = r<<4 | rune(c-'A'+10)
			default:
				return 0, false
			}
		}
		return r, true
	}
	extra := 0
	j := start + 1
	for ; j < len(s) && s[j] != '"'; j++ {
		switch c := s[j]; {
		case c == '<' || c == '>' || c == '&':
			extra += 5
		case c == 0xE2 && j+2 < len(s) && s[j+1] == 0x80 && (s[j+2] == 0xA8 || s[j+2] == 0xA9):
			extra += 3
		case c == '\\':
			j++
			if j >= len(s) {
				return 0, 0, false
			}
			if s[j] != 'u' {
				continue
			}
			r, ok := hex4(j + 1)
			if !ok {
				return 0, 0, false
			}
			switch {
			case r >= 0xDC00 && r <= 0xDFFF:
				return 0, 0, false // unpaired low surrogate
			case r >= 0xD800 && r <= 0xDBFF:
				if j+6 >= len(s) || s[j+5] != '\\' || s[j+6] != 'u' {
					return 0, 0, false
				}
				lo, ok := hex4(j + 7)
				if !ok || lo < 0xDC00 || lo > 0xDFFF {
					return 0, 0, false
				}
				j += 10
			default:
				j += 4
			}
		}
	}
	if j >= len(s) {
		return 0, 0, false
	}
	return j, j - start + 1 + extra, true
}

// indentedSize predicts the byte length and line-break count of the
// MarshalIndent("", "  ") form of an already validated JSON text without
// building it, aborting once limit is exceeded.
func indentedSize(s string, limit int) (size, lines int, ok bool) {
	depth := 0
	nextNonSpace := func(i int) byte {
		for ; i < len(s); i++ {
			switch s[i] {
			case ' ', '\t', '\r', '\n':
			default:
				return s[i]
			}
		}
		return 0
	}
	nl := func() {
		size += 1 + 2*depth
		lines++
	}
	for i := 0; i < len(s); i++ {
		if size > limit {
			return 0, 0, false
		}
		switch c := s[i]; c {
		case ' ', '\t', '\r', '\n':
		case '"':
			j, n, ok := scanString(s, i)
			if !ok {
				return 0, 0, false
			}
			size += n
			i = j
		case '{', '[':
			closer := byte('}')
			if c == '[' {
				closer = ']'
			}
			if nextNonSpace(i+1) == closer {
				size += 2
				for s[i] != closer {
					i++
				}
				continue
			}
			size++
			depth++
			nl()
		case '}', ']':
			depth--
			nl()
			size++
		case ',':
			size++
			nl()
		case ':':
			size += 2
		default:
			size++
		}
	}
	return size, lines, size <= limit
}
