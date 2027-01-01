package sub

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
)

var xhttpSessionSpellings = [...][2]string{
	{"sessionPlacement", "sessionIDPlacement"},
	{"sessionKey", "sessionIDKey"},
}

type xhttpRawField struct {
	value    json.RawMessage
	start    int
	repeated bool
}

type xhttpRawObject struct {
	fields map[string]xhttpRawField
	end    int // offset of the closing brace
}

// Read one object layer, retaining raw values and duplicate member names.
// A map decoded via float64 or last-wins alone cannot safely drive the edit.
func readXHTTPRawObject(raw []byte) (xhttpRawObject, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return xhttpRawObject{}, false
	}
	fields := make(map[string]xhttpRawField)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		var value json.RawMessage
		if err != nil || !ok || d.Decode(&value) != nil {
			return xhttpRawObject{}, false
		}
		_, repeated := fields[name]
		fields[name] = xhttpRawField{value, int(d.InputOffset()) - len(value), repeated}
	}
	token, err := d.Token()
	offset := int(d.InputOffset())
	if err != nil || token != json.Delim('}') {
		return xhttpRawObject{}, false
	}
	if _, err := d.Token(); err != io.EOF {
		return xhttpRawObject{}, false
	}
	return xhttpRawObject{fields, offset - 1}, true
}

type xhttpAliasEdit struct {
	start, end int
	value      []byte
}

// Fill both spellings independently, but only after checking the whole group.
// A conflict, repeated name or unsupported member leaves both pairs alone.
func (obj xhttpRawObject) xhttpAliasEdits() ([]xhttpAliasEdit, bool) {
	var values [len(xhttpSessionSpellings)][2]string
	for i, pair := range xhttpSessionSpellings {
		for j, name := range pair {
			if field, exists := obj.fields[name]; exists {
				if field.repeated || field.value[0] != '"' || json.Unmarshal(field.value, &values[i][j]) != nil {
					return nil, false
				}
			}
			if i == 0 {
				switch values[i][j] {
				case "", "path", "cookie", "header", "query":
				default:
					return nil, false
				}
			}
		}
		if old, current := values[i][0], values[i][1]; old != "" && current != "" && old != current {
			return nil, false
		}
	}

	var edits []xhttpAliasEdit
	var appendFields []byte
	for i, pair := range xhttpSessionSpellings {
		for j, name := range pair {
			if values[i][j] != "" || values[i][1-j] == "" {
				continue
			}
			encoded, _ := json.Marshal(values[i][1-j])
			if field, exists := obj.fields[name]; exists {
				edits = append(edits, xhttpAliasEdit{field.start, field.start + len(field.value), encoded})
			} else {
				// An unset spelling can only be filled from a present partner,
				// so this object already has at least one member.
				appendFields = append(appendFields, `,"`+name+`":`...)
				appendFields = append(appendFields, encoded...)
			}
		}
	}
	if len(appendFields) != 0 {
		edits = append(edits, xhttpAliasEdit{obj.end, obj.end, appendFields})
	}
	return edits, true
}

// xhttpExactInt handles a JSON number that must be an exact signed integer.
// Bound exponent growth before allocating any zero padding. Tokens have
// already been validated by the JSON decoder.
func xhttpExactInt(token string, bits int) (int64, bool) {
	if n, err := strconv.ParseInt(token, 10, bits); err == nil {
		return n, true
	}
	negative := strings.HasPrefix(token, "-")
	token = strings.TrimPrefix(token, "-")
	mantissa, exponent, hasExponent := token, "", false
	if i := strings.IndexAny(token, "eE"); i >= 0 {
		mantissa, exponent, hasExponent = token[:i], token[i+1:], true
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return 0, true
	}
	significant := strings.TrimRight(digits, "0")
	shift := len(digits) - len(significant) - len(fraction)
	if hasExponent {
		e, err := strconv.Atoi(exponent)
		// Only exponents that yield 0–19 trailing zeros can be relevant.
		if err != nil || e < -shift || e > 19-shift {
			return 0, false
		}
		shift += e
	}
	if shift < 0 || shift > 19 || len(significant)+shift > 19 {
		return 0, false
	}
	digits = significant + strings.Repeat("0", shift)
	if negative {
		digits = "-" + digits
	}
	n, err := strconv.ParseInt(digits, 10, bits)
	return n, err == nil
}

func (obj xhttpRawObject) appendIntegerEdits(edits []xhttpAliasEdit, offset, bits int, names ...string) []xhttpAliasEdit {
	for _, name := range names {
		field, exists := obj.fields[name]
		if !exists || field.repeated || !bytes.ContainsAny(field.value, ".eE") {
			continue
		}
		first := field.value[0]
		if first != '-' && (first < '0' || first > '9') {
			continue
		}
		if n, ok := xhttpExactInt(string(field.value), bits); ok {
			start := offset + field.start
			edits = append(edits, xhttpAliasEdit{start, start + len(field.value), strconv.AppendInt(nil, n, 10)})
		}
	}
	return edits
}

// Restore integer syntax for the fields the typed reader consumes. Links
// emit only a subset of those fields; the JSON feed carries the full object.
func (obj xhttpRawObject) appendClientIntegerEdits(edits []xhttpAliasEdit, offset int, forJSON bool) []xhttpAliasEdit {
	edits = obj.appendIntegerEdits(edits, offset, 32, "uplinkChunkSize", "scMaxEachPostBytes", "scMinPostsIntervalMs")
	if forJSON {
		edits = obj.appendIntegerEdits(edits, offset, 64, "scMaxBufferedPosts")
		edits = obj.appendIntegerEdits(edits, offset, 32, "serverMaxHeaderBytes", "xPaddingBytes", "sessionIDLength", "scStreamUpServerSecs")
	}
	if field, exists := obj.fields["xmux"]; exists && !field.repeated {
		if xmux, ok := readXHTTPRawObject(field.value); ok {
			edits = xmux.appendIntegerEdits(edits, offset+field.start, 64, "hKeepAlivePeriod")
			edits = xmux.appendIntegerEdits(edits, offset+field.start, 32, "maxConcurrency", "maxConnections", "cMaxReuseTimes",
				"hMaxRequestTimes", "hMaxReusableSecs")
		}
	}
	return edits
}

// projectXHTTPClientSettings is shared by the link and JSON renderers. Keeping
// raw bytes avoids changing unknown fields or rounding numbers on the edited path.
// A non-nil, unchanged result is a payload the JSON renderer should keep raw
// (an unsupported or ambiguous configuration), not input for link adaptation.
func projectXHTTPClientSettings(stream string, forJSON bool) (json.RawMessage, bool) {
	root, ok := readXHTTPRawObject([]byte(stream))
	if !ok || root.fields["network"].repeated {
		return nil, false
	}
	field := root.fields["xhttpSettings"]
	if field.repeated {
		return nil, false
	}
	xhttp, ok := readXHTTPRawObject(field.value)
	if !ok {
		return nil, false
	}
	active, offset := xhttp, 0
	if extra, exists := xhttp.fields["extra"]; exists {
		if extra.repeated {
			return field.value, false
		}
		if bytes.Equal(extra.value, []byte("null")) {
			return nil, false
		}
		active, ok = readXHTTPRawObject(extra.value)
		if !ok {
			return field.value, false
		}
		offset = extra.start
	}
	edits, allowed := active.xhttpAliasEdits()
	if !allowed {
		return field.value, false
	}
	if len(edits) == 0 {
		return nil, false // keep the existing serializer and its stock bytes
	}
	for i := range edits {
		edits[i].start += offset
		edits[i].end += offset
	}
	if forJSON && offset != 0 {
		// The reader decodes the outer typed fields before Build applies extra.
		// Keep both layers decodable without adding aliases to the outer one.
		edits = xhttp.appendClientIntegerEdits(edits, 0, true)
	}
	edits = active.appendClientIntegerEdits(edits, offset, forJSON)
	slices.SortFunc(edits, func(a, b xhttpAliasEdit) int { return a.start - b.start })
	out := make(json.RawMessage, 0, len(field.value))
	end := 0
	for _, edit := range edits {
		out = append(out, field.value[end:edit.start]...)
		out = append(out, edit.value...)
		end = edit.end
	}
	return append(out, field.value[end:]...), true
}

func applyXHTTPClientLinkProjection(source string, stream map[string]any) {
	if network, _ := stream["network"].(string); network != "xhttp" {
		return
	}
	if projected, changed := projectXHTTPClientSettings(source, false); changed {
		d := json.NewDecoder(bytes.NewReader(projected))
		d.UseNumber()
		var xhttp map[string]any
		if d.Decode(&xhttp) == nil {
			stream["xhttpSettings"] = xhttp
		}
	}
}
