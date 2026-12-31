package xray

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"
)

var errIncompatibleClientJSON = errors.New("incompatible client JSON")

// FlatClientJSONRequested checks the raw query of a client JSON request.
// Count all xray keys so a malformed duplicate value cannot be discarded
// before detecting an otherwise valid flat opt-in.
func FlatClientJSONRequested(rawQuery string) (bool, error) {
	var flat bool
	var selectors int
	for pair := range strings.SplitSeq(rawQuery, "&") {
		key, value, _ := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(key)
		if err != nil || key != "xray" {
			continue
		}
		selectors++
		value, err = url.QueryUnescape(value)
		flat = flat || (err == nil && value == "flat")
	}
	if flat && selectors > 1 {
		return false, errors.New("ambiguous xray selector")
	}
	return flat, nil
}

// FlatClientJSON projects a complete subscription response without changing
// the input. The list endpoint requires an array; the dedicated JSON endpoint
// serves an object for one profile and an array for several. This checks the
// response framing and projection, not general Xray config validity.
func FlatClientJSON(body []byte, listOnly bool) ([]byte, error) {
	body = bytes.Trim(body, " \t\r\n")
	if len(body) == 0 || !utf8.Valid(body) {
		return nil, errIncompatibleClientJSON
	}
	if body[0] == '{' && !listOnly && json.Valid(body) {
		return flatClientJSONProfile(body)
	}
	var profiles []json.RawMessage
	if body[0] != '[' || json.Unmarshal(body, &profiles) != nil || len(profiles) == 0 || (!listOnly && len(profiles) == 1) {
		return nil, errIncompatibleClientJSON
	}
	for i, profile := range profiles {
		flat, err := flatClientJSONProfile(profile)
		if err != nil {
			return nil, err
		}
		profiles[i] = flat
	}
	var result bytes.Buffer
	encoder := json.NewEncoder(&result)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if encoder.Encode(profiles) != nil {
		return nil, errIncompatibleClientJSON
	}
	return bytes.TrimSuffix(result.Bytes(), []byte("\n")), nil
}

func flatClientJSONProfile(profile []byte) ([]byte, error) {
	if len(profile) == 0 || profile[0] != '{' {
		return nil, errIncompatibleClientJSON
	}
	// The caller syntax-checked the whole document. Locate the original
	// outbounds span so no other fields need to be decoded or re-encoded.
	d := json.NewDecoder(bytes.NewReader(profile))
	_, _ = d.Token()
	var outbounds json.RawMessage
	var end int
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return nil, errIncompatibleClientJSON
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, errIncompatibleClientJSON
		}
		if strings.EqualFold(name, "outbounds") {
			if outbounds != nil {
				return nil, errIncompatibleClientJSON
			}
			outbounds = value
			end = int(d.InputOffset())
		}
	}
	var entries []json.RawMessage
	if json.Unmarshal(outbounds, &entries) != nil || len(entries) == 0 {
		return nil, errIncompatibleClientJSON
	}
	for _, entry := range entries {
		fields, err := decodeOutboundCompatObject(entry)
		protocol := strings.ToLower(outboundCompatString(fields["protocol"].value))
		if err != nil || strings.TrimSpace(protocol) == "" {
			return nil, errIncompatibleClientJSON
		}
		switch protocol {
		case "vless", "vmess", "trojan", "shadowsocks", "socks", "http":
			settings := fields["settings"].value
			if len(settings) == 0 || settings[0] != '{' || legacyOutboundMuxEnabled(entry) {
				return nil, errIncompatibleClientJSON
			}
		}
	}
	flat, err := FlatOutboundSettings(outbounds)
	if err != nil {
		return nil, errIncompatibleClientJSON
	}
	result := make([]byte, 0, len(profile)-len(outbounds)+len(flat))
	result = append(result, profile[:end-len(outbounds)]...)
	result = append(result, flat...)
	return append(result, profile[end:]...), nil
}
