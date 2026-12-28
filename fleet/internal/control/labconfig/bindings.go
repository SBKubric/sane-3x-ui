package labconfig

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

const maxBindings = 128

var (
	// Use the same UUID and decimal forms as enrollment.Identity.
	uuid        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	generation  = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	fingerprint = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func parseBindings(data []byte) ([]enrollment.Identity, bool) {
	if !utf8.Valid(data) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if !takeDelimiter(dec, '[') {
		return nil, false
	}
	var bindings []enrollment.Identity
	nodes, fingerprints := make(map[string]bool), make(map[string]bool)
	for dec.More() {
		if len(bindings) == maxBindings {
			return nil, false
		}
		i, ok := readIdentity(dec)
		if !ok || nodes[i.NodeID] || fingerprints[i.Fingerprint] {
			return nil, false
		}
		nodes[i.NodeID], fingerprints[i.Fingerprint] = true, true
		bindings = append(bindings, i)
	}
	if len(bindings) == 0 || !takeDelimiter(dec, ']') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return bindings, true
}

func readIdentity(dec *json.Decoder) (enrollment.Identity, bool) {
	if !takeDelimiter(dec, '{') {
		return enrollment.Identity{}, false
	}
	var i enrollment.Identity
	// Collect the exact keys via Token: unmarshalling into a struct or map
	// would otherwise overwrite duplicates or accept case variants.
	fields := map[string]*string{
		"nodeId": &i.NodeID, "fingerprint": &i.Fingerprint,
		"incarnation": &i.Incarnation, "generation": &i.Generation,
	}
	for dec.More() {
		key, err := dec.Token()
		name, _ := key.(string)
		field, found := fields[name]
		if err != nil || !found {
			return enrollment.Identity{}, false
		}
		value, err := dec.Token()
		text, ok := value.(string)
		if err != nil || !ok {
			return enrollment.Identity{}, false
		}
		*field = text
		delete(fields, name)
	}
	return i, len(fields) == 0 && takeDelimiter(dec, '}') &&
		uuid.MatchString(i.NodeID) && uuid.MatchString(i.Incarnation) &&
		fingerprint.MatchString(i.Fingerprint) && generation.MatchString(i.Generation)
}

func takeDelimiter(dec *json.Decoder, delim json.Delim) bool {
	token, err := dec.Token()
	return err == nil && token == delim
}
