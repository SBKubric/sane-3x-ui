package profileack

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

// wireAck is a private decoding target for the existing CT/CE/CF wire DTOs,
// not an alternative wire format or a source of owner state.
type wireAck struct {
	operationID, assignmentID, incarnation, chainID, profileID, subscriptionID         string
	desiredAssignment, appliedAssignment, desiredProfile, appliedProfile               string
	desiredRevision, documentRevision, topologyRevision, runtimeDigest, status, access string
	verifiedAt                                                                         time.Time
	descriptor                                                                         *feed.Descriptor
}

func decodeAck(wire []byte, allowDescriptor bool) (wireAck, bool) {
	var a wireAck
	if !validUnicode(wire) {
		return a, false
	}
	var verifiedAt string
	fields := members{
		"operationId": &a.operationID, "scopeId": &a.assignmentID, "agentIncarnation": &a.incarnation,
		"chainId": &a.chainID, "profileId": &a.profileID, "subscriptionId": &a.subscriptionID,
		"desiredGeneration": &a.desiredAssignment, "appliedGeneration": &a.appliedAssignment,
		"desiredProfileGeneration": &a.desiredProfile, "appliedProfileGeneration": &a.appliedProfile,
		"desiredRevision": &a.desiredRevision, "documentRevision": &a.documentRevision, "topologyRevision": &a.topologyRevision,
		"runtimeDigest": &a.runtimeDigest, "status": &a.status, "effectiveAccess": &a.access, "verifiedAt": &verifiedAt,
	}
	const descriptor = "profileDescriptor"
	if allowDescriptor {
		fields[descriptor] = func(d *json.Decoder) bool {
			a.descriptor = new(feed.Descriptor)
			return readDescriptor(d, a.descriptor)
		}
	}
	d := json.NewDecoder(bytes.NewReader(wire))
	if !readObject(d, fields, descriptor) {
		return wireAck{}, false
	}
	if _, err := d.Token(); err != io.EOF {
		return wireAck{}, false
	}
	if a.status != "APPLIED" || a.runtimeDigest == "" || (a.access != "ALLOW" && a.access != "DENY") ||
		(a.descriptor != nil && a.access != "ALLOW") {
		return wireAck{}, false
	}
	for _, v := range []string{a.operationID, a.assignmentID, a.incarnation, a.chainID, a.profileID, a.subscriptionID} {
		if !id(v) {
			return wireAck{}, false
		}
	}
	for _, v := range []string{a.desiredAssignment, a.appliedAssignment, a.desiredProfile, a.appliedProfile,
		a.desiredRevision, a.documentRevision, a.topologyRevision} {
		if !decimal(v) {
			return wireAck{}, false
		}
	}
	if !timestamp.MatchString(verifiedAt) {
		return wireAck{}, false
	}
	var err error
	a.verifiedAt, err = time.Parse(time.RFC3339Nano, verifiedAt)
	if err != nil || a.verifiedAt.Year() == 0 {
		return wireAck{}, false
	}
	return a, true
}

func (a wireAck) matchesFence(f feed.Fence) bool {
	return a.operationID == f.OperationID && a.incarnation == f.AgentIncarnation &&
		a.desiredAssignment == f.AssignmentGeneration && a.appliedAssignment == f.AssignmentGeneration &&
		a.desiredProfile == f.ProfileGeneration && a.appliedProfile == f.ProfileGeneration &&
		a.desiredRevision == f.DesiredRevision && a.documentRevision == f.DocumentRevision && a.topologyRevision == f.TopologyRevision
}

func readDescriptor(d *json.Decoder, p *feed.Descriptor) bool {
	s := &p.Scope
	return readObject(d, members{
		"configRef": &p.ConfigRef,
		"scope": func(d *json.Decoder) bool {
			return readObject(d, members{
				"chainId": &s.ChainID, "profileId": &s.ProfileID, "subscriptionId": &s.SubscriptionID,
				"protocol": &s.Protocol, "role": &s.Role,
			}, "")
		},
	}, "") && id(p.ConfigRef) && id(s.ChainID) && id(s.ProfileID) && id(s.SubscriptionID) &&
		trafficProtocol(s.Protocol) && profileRole(s.Role)
}

// All members except optional are required. Token decoding matches exact
// semantic names (escaped spelling included) and never silently replaces a
// duplicate, accepts a case alias, or coerces null into an empty Go value.
type members map[string]any // string destinations or nested object readers

func readObject(d *json.Decoder, fields members, optional string) bool {
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return false
	}
	for d.More() {
		k, err := d.Token()
		key, ok := k.(string)
		if err != nil || !ok {
			return false
		}
		switch dst := fields[key].(type) {
		case *string:
			v, err := d.Token()
			s, ok := v.(string)
			if err != nil || !ok {
				return false
			}
			*dst = s
		case func(*json.Decoder) bool:
			if !dst(d) {
				return false
			}
		default:
			return false
		}
		delete(fields, key)
	}
	delete(fields, optional)
	end, err := d.Token()
	return err == nil && end == json.Delim('}') && len(fields) == 0
}

// encoding/json replaces invalid UTF-8 and unpaired escaped surrogates by
// U+FFFD. Reject both before decoding so no submitted evidence is repaired.
// The JSON decoder remains responsible for all other lexical/syntax checks.
func validUnicode(wire []byte) bool {
	if !utf8.Valid(wire) {
		return false
	}
	for i := 0; i < len(wire); i++ {
		if wire[i] != '\\' || i+1 == len(wire) {
			continue
		}
		i++
		if wire[i] != 'u' {
			continue
		}
		v, ok := hexEscape(wire[i+1:])
		if !ok || (v >= 0xDC00 && v <= 0xDFFF) {
			return false
		}
		i += 4
		if v >= 0xD800 && v <= 0xDBFF {
			if len(wire)-i < 7 || wire[i+1] != '\\' || wire[i+2] != 'u' {
				return false
			}
			low, ok := hexEscape(wire[i+3:])
			if !ok || low < 0xDC00 || low > 0xDFFF {
				return false
			}
			i += 6
		}
	}
	return true
}

func hexEscape(b []byte) (uint64, bool) {
	if len(b) < 4 {
		return 0, false
	}
	v, err := strconv.ParseUint(string(b[:4]), 16, 16)
	return v, err == nil
}

var canonicalID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var timestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)

func id(value string) bool { return canonicalID.MatchString(value) }

func decimal(value string) bool {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return false
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}
