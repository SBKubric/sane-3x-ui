package heartbeat_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
)

func serveFixture(wire string) *httptest.ResponseRecorder {
	repo, peer, leaf := newFixture()
	w := httptest.NewRecorder()
	heartbeat.New(enrollment.New(repo, nil), fixedPeer(peer)).ServeHTTP(w, newRequest(wire, leaf))
	return w
}

func TestCHClosedNeutralShape(t *testing.T) {
	fixture := loadCHRequests(t)
	assertDenial(t, serveFixture(fixture.Valid["AssignedHeartbeatRequest"].Wire), "INVALID_SYNTAX")
	pending := 0
	for _, tc := range fixture.Invalid {
		if tc.Schema != "PendingHeartbeatRequest" {
			continue
		}
		pending++
		t.Run(tc.Name, func(t *testing.T) {
			var payload map[string]json.RawMessage
			if err := json.Unmarshal([]byte(fixture.Valid[tc.Schema].Wire), &payload); err != nil {
				t.Fatal(err)
			}
			payload[tc.Field] = tc.Value
			wire, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			assertDenial(t, serveFixture(string(wire)), "INVALID_SYNTAX")
		})
	}
	if pending == 0 {
		t.Fatal("CH fixture is missing PendingHeartbeatRequest denials")
	}
}

func TestStrictJSONDecoding(t *testing.T) {
	wire := loadCHRequests(t).Valid["PendingHeartbeatRequest"].Wire
	for _, tc := range []struct{ name, from, to string }{
		{"root case alias", `"nodeId"`, `"NODEID"`},
		{"offer case alias", `"offer"`, `"Offer"`},
		{"nested case alias", `"protocolVersions"`, `"ProtocolVersions"`},
		{"root duplicate", `"nodeId":`, `"nodeId":"` + nodeID + `","nodeId":`},
		{"escaped root duplicate", `"nodeId":`, `"node\u0049d":"` + nodeID + `","nodeId":`},
		{"nested duplicate", `"capabilities":[],`, `"capabilities":[],"capabilities":[],`},
		{"escaped nested duplicate", `"capabilities":[],`, `"capabilities":[],"capabilitie\u0073":[],`},
		{"offer duplicate", `"offer":`, `"offer":{},"offer":`},
		{"malformed UUID", nodeID, "D" + nodeID[1:]},
		{"wrong UUID variant", nodeID, strings.Replace(nodeID, "-8000-", "-7000-", 1)},
		{"invalid UTF-8", nodeID, nodeID + "\xff"},
		{"lone surrogate", nodeID, nodeID + `\ud800`},
		{"null node", `"` + nodeID + `"`, `null`},
		{"missing node", `"nodeId":"` + nodeID + `",`, ``},
		{"missing offer", wire, `{"nodeId":"` + nodeID + `"}`},
		{"null offer", wire, `{"nodeId":"` + nodeID + `","offer":null}`},
		{"missing protocolVersions", `"protocolVersions":["1"],`, ``},
		{"missing capabilities", `"capabilities":[],`, ``},
		{"missing protocols", `,"protocols":[]`, ``},
		{"null protocolVersions", `"protocolVersions":["1"]`, `"protocolVersions":null`},
		{"null capabilities", `"capabilities":[]`, `"capabilities":null`},
		{"null protocols", `"protocols":[]`, `"protocols":null`},
		{"null array member", `"protocols":[]`, `"protocols":[null]`},
		{"numeric version", `["1"]`, `[1]`},
		{"boolean capability", `"capabilities":[]`, `"capabilities":[true]`},
		{"nested capability", `"capabilities":[]`, `"capabilities":[["A"]]`},
		{"scalar protocols", `"protocols":[]`, `"protocols":"VLESS"`},
		{"object capabilities", `"capabilities":[]`, `"capabilities":{}`},
		{"empty versions", `["1"]`, `[]`},
		{"zero version", `["1"]`, `["0"]`},
		{"padded version", `["1"]`, `["01"]`},
		{"repeated version", `["1"]`, `["1","\u0031"]`},
		{"repeated capability", `"capabilities":[]`, `"capabilities":["ROLE_EDGE","ROLE_EDGE"]`},
		{"repeated protocol", `"protocols":[]`, `"protocols":["VLESS","VLESS"]`},
		{"invalid capability token", `"capabilities":[]`, `"capabilities":["ROLE__EDGE"]`},
		{"unknown traffic protocol", `"protocols":[]`, `"protocols":["MTPROTO"]`},
		{"trailing object", wire, wire + `{}`},
		{"trailing scalar", wire, wire + ` true`},
		{"trailing garbage", wire, wire + `!`},
		{"trailing non-JSON whitespace", wire, wire + "\u00a0"},
		{"UTF-8 BOM", wire, "\ufeff" + wire},
		{"malformed", wire, wire[:len(wire)-1]},
		{"empty body", wire, ""},
		{"array root", wire, `[]`},
		{"null root", wire, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(wire, tc.from) {
				t.Fatal("test replacement does not match canonical fixture")
			}
			assertDenial(t, serveFixture(strings.Replace(wire, tc.from, tc.to, 1)), "INVALID_SYNTAX")
		})
	}
}

func TestCTValidOfferVariants(t *testing.T) {
	wire := loadCHRequests(t).Valid["PendingHeartbeatRequest"].Wire
	wire = strings.Replace(wire, `["1"]`, `["99999999999999999999999999999999999999","\u0031"]`, 1)
	wire = strings.Replace(wire, `"capabilities":[]`, `"capabilities":["UNKNOWN_TOKEN","ROLE_REAL","PROFILE_DESCRIPTOR_V1"]`, 1)
	wire = strings.Replace(wire, `"protocols":[]`, `"protocols":["VLESS","AWG","WG"]`, 1)
	wire = strings.Replace(wire, `"nodeId"`, `"node\u0049d"`, 1)
	w := serveFixture(" \r\n\t" + wire + " \r\n\t")
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("expected empty 204 for a valid CT offer; got %d %q", w.Code, w.Body)
	}
}

func TestBodyReadCeiling(t *testing.T) {
	const limit = 16 * 1024
	wire := loadCHRequests(t).Valid["PendingHeartbeatRequest"].Wire
	atLimit := wire + strings.Repeat(" ", limit-len(wire))
	for _, tc := range []struct {
		name, body string
		length     int64
		want       int
		readMax    int
	}{
		{"exact limit", atLimit, int64(len(atLimit)), http.StatusNoContent, limit},
		{"exact streaming limit", atLimit, -1, http.StatusNoContent, limit},
		{"one byte over declared", atLimit + " ", int64(len(atLimit) + 1), http.StatusBadRequest, 0},
		{"stream over limit", atLimit + strings.Repeat(" ", limit), -1, http.StatusBadRequest, limit + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, peer, leaf := newFixture()
			r := newRequest(tc.body, leaf)
			r.ContentLength = tc.length
			reader := strings.NewReader(tc.body)
			r.Body = io.NopCloser(reader)
			w := httptest.NewRecorder()
			heartbeat.New(enrollment.New(repo, nil), fixedPeer(peer)).ServeHTTP(w, r)
			if w.Code != tc.want || len(tc.body)-reader.Len() != tc.readMax {
				t.Fatalf("want status %d and %d body bytes read; got %d %q and %d bytes read", tc.want, tc.readMax, w.Code, w.Body, len(tc.body)-reader.Len())
			}
			if tc.want == http.StatusBadRequest {
				assertDenial(t, w, "INVALID_SYNTAX")
			}
		})
	}
}

func TestBodyReadErrorIsInvalidSyntax(t *testing.T) {
	wire := loadCHRequests(t).Valid["PendingHeartbeatRequest"].Wire
	repo, peer, leaf := newFixture()
	r := newRequest(wire, leaf)
	r.Body = &readSpy{read: func(p []byte) (int, error) { return copy(p, wire), io.ErrUnexpectedEOF }}
	w := httptest.NewRecorder()
	heartbeat.New(enrollment.New(repo, nil), fixedPeer(peer)).ServeHTTP(w, r)
	assertDenial(t, w, "INVALID_SYNTAX")
	if repo.reads != 0 {
		t.Fatal("a body read error must prevent the final Agent call")
	}
}

func TestRouteAndHTTPMetadataAreStrict(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*http.Request)
	}{
		{"wrong method", func(r *http.Request) { r.Method = http.MethodPut }},
		{"trailing slash", func(r *http.Request) { r.URL.Path += "/" }},
		{"prefixed path", func(r *http.Request) { r.URL.Path = "/local" + path }},
		{"escaped path", func(r *http.Request) { r.URL.RawPath = "/agent/v1/%68eartbeat" }},
		{"query", func(r *http.Request) { r.URL.RawQuery = "mode=pending" }},
		{"empty query", func(r *http.Request) { r.URL.ForceQuery = true }},
		{"missing content type", func(r *http.Request) { r.Header.Del("Content-Type") }},
		{"non-json content type", func(r *http.Request) { r.Header.Set("Content-Type", "application/problem+json") }},
		{"multiple content types", func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }},
		{"unsupported charset", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=latin1") }},
		{"extra media parameter", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8; mode=x") }},
		{"duplicate charset", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8; charset=utf-8") }},
		{"extended charset alias", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset*=utf-8''utf-8") }},
		{"dangling media parameter separator", func(r *http.Request) { r.Header.Set("Content-Type", "application/json;") }},
		{"gzip encoding", func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }},
		{"identity encoding", func(r *http.Request) { r.Header.Set("Content-Encoding", "identity") }},
		{"empty encoding header", func(r *http.Request) { r.Header.Set("Content-Encoding", "") }},
		{"announced encoding trailer", func(r *http.Request) { r.Trailer = http.Header{"Content-Encoding": nil} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, peer, leaf := newFixture()
			r := newRequest("", leaf)
			tc.alter(r)
			spy := &readSpy{read: func([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }}
			r.Body = spy
			w := httptest.NewRecorder()
			heartbeat.New(enrollment.New(repo, nil), fixedPeer(peer)).ServeHTTP(w, r)
			assertDenial(t, w, "INVALID_SYNTAX")
			if spy.reads != 0 || repo.reads != 0 {
				t.Fatalf("bad route/metadata caused %d body reads and %d final repository reads", spy.reads, repo.reads)
			}
		})
	}
}
