package xray

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// ProjectRuntimeXHTTPStreamSettings adds only the current XHTTP session names
// to the effective option object. An unsupported or unmodified stream is
// returned verbatim. This is a runtime projection, not a storage migration.
func ProjectRuntimeXHTTPStreamSettings(raw string) string {
	stream, ok := readXHTTPObject([]byte(raw))
	if !ok || !stream.hasCanonicalXHTTP() {
		return raw
	}
	for _, selector := range []string{"network", "method"} {
		if _, ok := stream.canonical(selector); !ok {
			return raw
		}
	}
	index, ok := stream.canonical("xhttpSettings")
	if !ok || index < 0 {
		return raw
	}
	settings, ok := readXHTTPObject(stream[index].value)
	if !ok {
		return raw
	}
	extra, ok := settings.canonical("extra")
	if !ok {
		return raw
	}
	options := settings
	if extra >= 0 {
		// An explicit null or malformed extra never falls back to outer
		// options. The core decodes an object exactly once, not recursively.
		options, ok = readXHTTPObject(settings[extra].value)
		if !ok {
			return raw
		}
	}
	if options, ok = projectXHTTPSessionNames(options); !ok {
		return raw
	}
	if extra >= 0 {
		settings[extra].value = options.encode()
	} else {
		settings = options
	}
	stream[index].value = settings.encode()
	return string(stream.encode())
}

func projectXHTTPSessionNames(options xhttpObject) (xhttpObject, bool) {
	type addition struct {
		index int
		field xhttpField
	}
	var additions []addition
	for _, pair := range [][2]string{{"sessionPlacement", "sessionIDPlacement"}, {"sessionKey", "sessionIDKey"}} {
		old, from, okOld := options.stringOption(pair[0])
		current, to, okCurrent := options.stringOption(pair[1])
		if !okOld || !okCurrent || old != "" && current != "" && old != current {
			return nil, false // Neither spelling pair may be filled.
		}
		if pair[0] == "sessionPlacement" && (!validXHTTPSessionPlacement(old) || !validXHTTPSessionPlacement(current)) {
			return nil, false
		}
		if old != "" && current == "" {
			additions = append(additions, addition{to, xhttpField{pair[1], options[from].value}})
		}
	}
	for _, add := range additions {
		if add.index < 0 {
			options = append(options, add.field)
		} else {
			options[add.index] = add.field
		}
	}
	return options, len(additions) > 0
}

func validXHTTPSessionPlacement(value string) bool {
	switch value {
	case "", "path", "cookie", "header", "query":
		return true
	default:
		return false
	}
}

// PrepareRuntimeInboundStreamSettings applies the existing panel-only stream
// filter. XHTTP has already been projected from the original JSON by the model;
// don't round its numbers or discard ambiguous fields during filtering.
func PrepareRuntimeInboundStreamSettings(raw []byte) ([]byte, error) {
	object, ok := readXHTTPObject(raw)
	isXHTTP := ok && object.hasCanonicalXHTTP()
	var stream map[string]any
	if isXHTTP {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		_ = d.Decode(&stream) // readXHTTPObject already checked the syntax.
	} else {
		_ = json.Unmarshal(raw, &stream)
	}

	// Retain the existing last-value map behavior and TLS-before-REALITY priority.
	if tls, ok := stream["tlsSettings"].(map[string]any); ok {
		delete(tls, "settings")
	} else if reality, ok := stream["realitySettings"].(map[string]any); ok {
		delete(reality, "settings")
	}
	delete(stream, "externalProxy")
	if !isXHTTP {
		return json.MarshalIndent(stream, "", "  ")
	}

	var output any = stream
	if object.needsRawXHTTPPreservation() {
		// Restore only selectors and XHTTP options from the ordered input.
		// Unrelated siblings still come from the normal filtered map.
		var keep xhttpObject
		for _, f := range object {
			if matchesXHTTPName(f.name, "network", "method", "xhttpSettings") {
				if strings.EqualFold(f.name, "xhttpSettings") {
					f.value = filterRepeatedRuntimeXHTTPOptions(f.value, true)
				}
				keep = append(keep, f)
				delete(stream, f.name)
			}
		}
		rest, err := json.Marshal(stream)
		if err != nil {
			return nil, err
		}
		fields, _ := readXHTTPObject(rest)
		output = json.RawMessage(append(fields, keep...).encode())
	}
	wire, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return nil, err
	}
	return normalizeXHTTPRuntimeNumbers(wire), nil
}

// Keep the old stream map's ordinary number spelling without its float64
// rounding. Work on serialized numeric tokens, never strings or duplicate keys.
func normalizeXHTTPRuntimeNumbers(raw []byte) []byte {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var out []byte
	from := 0
	for {
		token, err := d.Token()
		if err != nil {
			break // raw was just marshaled, so this is EOF.
		}
		n, ok := token.(json.Number)
		if !ok {
			continue
		}
		if spelling := xhttpRuntimeNumberSpelling(n); spelling != string(n) {
			end := int(d.InputOffset())
			out = append(out, raw[from:end-len(n)]...)
			out = append(out, spelling...)
			from = end
		}
	}
	if from == 0 {
		return raw
	}
	return append(out, raw[from:]...)
}

func xhttpRuntimeNumberSpelling(n json.Number) string {
	raw := string(n)
	if !strings.ContainsAny(raw, ".eE") {
		return raw // An existing integer never needs conversion through a float.
	}
	digits, scale, ok := xhttpDecimalParts(raw)
	if !ok {
		return raw
	}
	// Use integer syntax for exact 64-bit values, including those a float
	// would round. Never expand an exponent into an unbounded string.
	if scale >= 0 && scale <= 20-len(strings.TrimPrefix(digits, "-")) {
		integer := digits + strings.Repeat("0", scale)
		if _, err := strconv.ParseInt(integer, 10, 64); err == nil {
			return integer
		}
		if _, err := strconv.ParseUint(integer, 10, 64); err == nil {
			return integer
		}
	}
	f, err := n.Float64()
	if err == nil {
		if old, err := json.Marshal(f); err == nil {
			if oldDigits, oldScale, ok := xhttpDecimalParts(string(old)); ok && oldDigits == digits && oldScale == scale {
				return string(old)
			}
		}
	}
	return raw
}

// Compare JSON decimals as a signed coefficient and scale, without rounding
// or expanding scientific notation. Only bounded exponents can match old wire.
func xhttpDecimalParts(raw string) (string, int, bool) {
	mantissa, sign := raw, ""
	if strings.HasPrefix(mantissa, "-") {
		sign, mantissa = "-", mantissa[1:]
	}
	var exponent string
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		exponent, mantissa = mantissa[i+1:], mantissa[:i]
	}
	var fractional int
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		fractional = len(mantissa) - i - 1
		mantissa = mantissa[:i] + mantissa[i+1:]
	}
	mantissa = strings.TrimLeft(mantissa, "0")
	if mantissa == "" {
		return sign + "0", 0, true
	}
	var scale int
	if exponent != "" {
		var err error
		scale, err = strconv.Atoi(exponent)
		const floatHeadroom = 400 // Includes the full float64 exponent range.
		bound := len(raw) + floatHeadroom
		if err != nil || scale < -bound || scale > bound {
			return "", 0, false
		}
	}
	digits := strings.TrimRight(mantissa, "0")
	return sign + digits, scale + len(mantissa) - len(digits) - fractional, true
}

// Read only the objects at the stream / xhttpSettings / extra boundaries.
// Keep order, duplicate names and raw values until alias decisions are finished.
type xhttpField struct {
	name  string
	value json.RawMessage
}

type xhttpObject []xhttpField

func readXHTTPObject(raw []byte) (xhttpObject, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(raw) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	_, _ = d.Token()
	var object xhttpObject
	for d.More() {
		name, _ := d.Token()
		var value json.RawMessage
		_ = d.Decode(&value)
		object = append(object, xhttpField{name.(string), value})
	}
	return object, true
}

func (o xhttpObject) canonical(name string) (int, bool) {
	index := -1
	for i, f := range o {
		if strings.EqualFold(f.name, name) {
			if index >= 0 || f.name != name {
				return -1, false
			}
			index = i
		}
	}
	return index, true
}

func (o xhttpObject) stringOption(name string) (string, int, bool) {
	i, ok := o.canonical(name)
	if !ok || i < 0 {
		return "", i, ok
	}
	var value *string
	if json.Unmarshal(o[i].value, &value) != nil || value == nil {
		return "", i, false
	}
	return *value, i, true
}

func (o xhttpObject) hasCanonicalXHTTP() bool {
	// Keep potentially ambiguous canonical fields in scope for the raw
	// filtering fallback, but never project them (see canonical above).
	network, settings := false, false
	for _, f := range o {
		switch f.name {
		case "network":
			var value string
			network = network || json.Unmarshal(f.value, &value) == nil && value == "xhttp"
		case "xhttpSettings":
			settings = true
		}
	}
	// The reader's legacy "method" selector takes priority if present.
	if i, ok := o.canonical("method"); ok && i >= 0 && !bytes.Equal(o[i].value, []byte("null")) {
		value, _, valid := o.stringOption("method")
		switch strings.ToLower(value) {
		case "xhttp", "splithttp":
			return network && settings && valid
		default:
			return false
		}
	}
	return network && settings
}

func (o xhttpObject) needsRawXHTTPPreservation() bool {
	i, ok := o.canonical("xhttpSettings")
	if !ok || o.repeatsXHTTPName("network", "method") {
		return true
	}
	if i < 0 || bytes.Equal(o[i].value, []byte("null")) {
		return false
	}
	settings, ok := readXHTTPObject(o[i].value)
	if !ok || settings.repeatsXHTTPName(xhttpSessionOptionNames[:]...) {
		return true
	}
	i, ok = settings.canonical("extra")
	if !ok {
		return true
	}
	if i < 0 || bytes.Equal(settings[i].value, []byte("null")) {
		return false
	}
	extra, ok := readXHTTPObject(settings[i].value)
	return !ok || extra.repeatsXHTTPName(xhttpSessionOptionNames[:]...)
}

var xhttpSessionOptionNames = [...]string{"sessionPlacement", "sessionIDPlacement", "sessionKey", "sessionIDKey"}

// The raw fallback retains alias members and the extra boundary in order.
// Ordinary repeated keys still use the stream map's last exact-key value.
func filterRepeatedRuntimeXHTTPOptions(raw json.RawMessage, outer bool) json.RawMessage {
	object, ok := readXHTTPObject(raw)
	if !ok {
		return raw
	}
	last := make(map[string]int, len(object))
	for i, f := range object {
		last[f.name] = i
	}
	kept, changed := object[:0], false
	for i, f := range object {
		if outer && strings.EqualFold(f.name, "extra") {
			// The reader examines extra once; don't descend into other options.
			filtered := filterRepeatedRuntimeXHTTPOptions(f.value, false)
			changed = changed || !bytes.Equal(filtered, f.value)
			f.value = filtered
		} else if last[f.name] != i && !matchesXHTTPName(f.name, xhttpSessionOptionNames[:]...) {
			changed = true
			continue
		}
		kept = append(kept, f)
	}
	if !changed {
		return raw
	}
	return kept.encode()
}

func (o xhttpObject) repeatsXHTTPName(names ...string) bool {
	for _, name := range names {
		seen := false
		for _, f := range o {
			if strings.EqualFold(f.name, name) {
				if seen {
					return true
				}
				seen = true
			}
		}
	}
	return false
}

func matchesXHTTPName(name string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.EqualFold(name, candidate) {
			return true
		}
	}
	return false
}

func (o xhttpObject) encode() []byte {
	data := []byte{'{'}
	for i, f := range o {
		if i != 0 {
			data = append(data, ',')
		}
		key, _ := json.Marshal(f.name)
		data = append(data, key...)
		data = append(data, ':')
		data = append(data, f.value...)
	}
	return append(data, '}')
}
