package heartbeat

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

const bodyLimit = 16 * 1024

func acceptsJSON(r *http.Request) bool {
	types := r.Header.Values("Content-Type")
	if _, encoded := r.Header["Content-Encoding"]; len(types) != 1 || encoded || hasRepresentationTrailer(r) {
		return false
	}
	base, param, hasParam := strings.Cut(types[0], ";")
	if strings.ToLower(strings.Trim(base, " \t")) != "application/json" {
		return false
	}
	if !hasParam {
		return true
	}
	// The MIME parser accepts duplicate identical params and extended aliases;
	// the wire allows just one ordinary charset parameter.
	key, _, present := strings.Cut(param, "=")
	if !present || strings.Contains(param, ";") || strings.ToLower(strings.Trim(key, " \t")) != "charset" {
		return false
	}
	_, params, err := mime.ParseMediaType(types[0])
	return err == nil && strings.ToLower(params["charset"]) == "utf-8"
}

func hasRepresentationTrailer(r *http.Request) bool {
	_, contentType := r.Trailer["Content-Type"]
	_, contentEncoding := r.Trailer["Content-Encoding"]
	return contentType || contentEncoding
}

func readReport(w http.ResponseWriter, r *http.Request) (enrollment.AgentTarget, enrollment.CapabilityOffer, error) {
	if r.Body == nil || r.ContentLength > bodyLimit {
		return enrollment.AgentTarget{}, enrollment.CapabilityOffer{}, enrollment.ErrInvalidSyntax
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
	if err != nil || !utf8.Valid(body) || hasRepresentationTrailer(r) {
		return enrollment.AgentTarget{}, enrollment.CapabilityOffer{}, enrollment.ErrInvalidSyntax
	}
	target, offer, ok := decodeReport(json.NewDecoder(bytes.NewReader(body)))
	if !ok {
		return enrollment.AgentTarget{}, enrollment.CapabilityOffer{}, enrollment.ErrInvalidSyntax
	}
	return target, offer, nil
}

func decodeReport(d *json.Decoder) (enrollment.AgentTarget, enrollment.CapabilityOffer, bool) {
	var target enrollment.AgentTarget
	var offer enrollment.CapabilityOffer
	if !closedObject(d, map[string]func() bool{
		"nodeId": func() bool {
			tok, err := d.Token()
			id, isString := tok.(string)
			target.NodeID = id
			return err == nil && isString && uuid.MatchString(id)
		},
		"offer": func() bool {
			return closedObject(d, map[string]func() bool{
				"protocolVersions": func() bool { return stringArray(d, &offer.ProtocolVersions) },
				"capabilities":     func() bool { return stringArray(d, &offer.Capabilities) },
				"protocols":        func() bool { return stringArray(d, &offer.Protocols) },
			})
		},
	}) {
		return target, offer, false
	}
	_, err := d.Token()
	// Lexical CT constraints, array uniqueness and intersection are checked
	// by Service.Agent, after it rechecks the requested node and membership.
	return target, offer, err == io.EOF
}

func closedObject(d *json.Decoder, required map[string]func() bool) bool {
	if !takeDelim(d, '{') {
		return false
	}
	for d.More() {
		tok, err := d.Token()
		name, isString := tok.(string)
		read := required[name]
		if err != nil || !isString || read == nil || !read() {
			return false
		}
		// Use the decoded key, so escape spellings cannot bypass duplicate
		// detection, and do not fold case as struct unmarshalling does.
		delete(required, name)
	}
	return len(required) == 0 && takeDelim(d, '}')
}

func stringArray(d *json.Decoder, into *[]string) bool {
	if !takeDelim(d, '[') {
		return false
	}
	values := []string{}
	for d.More() {
		tok, err := d.Token()
		value, isString := tok.(string)
		if err != nil || !isString {
			return false
		}
		values = append(values, value)
	}
	*into = values
	return takeDelim(d, ']')
}

func takeDelim(d *json.Decoder, want json.Delim) bool {
	tok, err := d.Token()
	return err == nil && tok == want
}
