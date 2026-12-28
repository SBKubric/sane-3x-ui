package neutral

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReportRejectsInvalidCHAndCTValuesBeforeDial(t *testing.T) {
	pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	var connections atomic.Int32
	s := startServer(t, pki, func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, tc := range []struct {
		name string
		edit func(*string, *Offer)
	}{
		{"noncanonical-node", func(n *string, _ *Offer) { *n = strings.ToUpper(*n) }},
		{"nil-node", func(n *string, _ *Offer) { *n = "00000000-0000-0000-0000-000000000000" }},
		{"noncanonical-node-variant", func(n *string, _ *Offer) { *n = "d0000000-0000-4000-7000-000000000003" }},
		{"missing-version", func(_ *string, o *Offer) { o.ProtocolVersions = nil }},
		{"duplicate-version", func(_ *string, o *Offer) { o.ProtocolVersions = []string{"1", "1"} }},
		{"zero-version", func(_ *string, o *Offer) { o.ProtocolVersions = []string{"0"} }},
		{"leading-zero", func(_ *string, o *Offer) { o.ProtocolVersions = []string{"01"} }},
		{"signed-version", func(_ *string, o *Offer) { o.ProtocolVersions = []string{"+1"} }},
		{"duplicate-capability", func(_ *string, o *Offer) { o.Capabilities = []string{"ROLE_EDGE", "ROLE_EDGE"} }},
		{"capability-whitespace", func(_ *string, o *Offer) { o.Capabilities = []string{"ROLE_EDGE\n"} }},
		{"capability-empty-component", func(_ *string, o *Offer) { o.Capabilities = []string{"ROLE__EDGE"} }},
		{"capability-invalid-utf8", func(_ *string, o *Offer) { o.Capabilities = []string{"EDGE\xff"} }},
		{"duplicate-protocol", func(_ *string, o *Offer) { o.Protocols = []string{"WG", "WG"} }},
		{"unknown-protocol", func(_ *string, o *Offer) { o.Protocols = []string{"MTPROTO"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, o := nodeID, Offer{ProtocolVersions: []string{"1"}}
			tc.edit(&n, &o)
			if err := Report(t.Context(), s.URL, pki.clientConfig(), n, o); err != errInput {
				t.Fatalf("expected redacted input error, got %v", err)
			}
		})
	}
	if got := connections.Load(); got != 0 {
		t.Fatalf("invalid offers opened %d network connections", got)
	}
}

func TestReportEncodedBodyLimitInclusive(t *testing.T) {
	pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	const prefix = `{"nodeId":"` + nodeID + `","offer":{"protocolVersions":["2","99999999999999999999"],"capabilities":["`
	const suffix = `"],"protocols":["VLESS","AWG","WG"]}}`
	var requests atomic.Int32
	s := startServer(t, pki, nil, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		got, err := io.ReadAll(io.LimitReader(r.Body, 16<<10+1))
		if err != nil || len(got) != 16<<10 || !strings.HasPrefix(string(got), prefix) || !strings.HasSuffix(string(got), suffix) {
			t.Errorf("unexpected body boundary or CT encoding (length = %d, error = %v)", len(got), err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	n := (16 << 10) - len(prefix) - len(suffix)
	for _, extra := range []int{0, 1, 16 << 10} {
		t.Run(strconv.Itoa(extra), func(t *testing.T) {
			o := Offer{
				ProtocolVersions: []string{"2", "99999999999999999999"},
				Capabilities:     []string{strings.Repeat("A", n+extra)},
				Protocols:        []string{"VLESS", "AWG", "WG"},
			}
			want := errInput
			if extra == 0 {
				want = nil
			}
			if err := Report(t.Context(), s.URL, pki.clientConfig(), nodeID, o); err != want {
				t.Fatalf("excess %d: got %v, want %v", extra, err, want)
			}
		})
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

func TestHeartbeatEndpointIsOnlyAnExplicitLoopbackHTTPSOrigin(t *testing.T) {
	for input, ip := range map[string]string{
		"https://127.0.0.1":       "127.0.0.1",
		"https://127.0.0.42:9742": "127.0.0.42",
		"https://[::1]":           "::1",
		"https://[::1]:9742":      "::1",
	} {
		if endpoint, gotIP, ok := heartbeatEndpoint(input); !ok || endpoint != input+"/agent/v1/heartbeat" || gotIP != ip {
			t.Errorf("unexpected resolution of loopback origin %q: %q, %q, %v", input, endpoint, gotIP, ok)
		}
	}
	// No connection is attempted to any input in this table.
	for _, input := range []string{
		"http://127.0.0.1:9742", "https:127.0.0.1:9742", "https:///127.0.0.1:9742",
		"https://localhost:9742", "https://128.0.0.1:9742", "https://[::]:9742",
		"https://127.1:9742", "https://127.0.0.01:9742", "https://[127.0.0.1]:9742", "https://::1",
		"https://127.0.0.1:", "https://127.0.0.1:0", "https://[::1]:65536", "https://[::1%25zone]:9742",
		"https://127.0.0.1/", "https://127.0.0.1/agent/v1/heartbeat", "https://127.0.0.1/%2e",
		"https://127.0.0.1?", "https://127.0.0.1#", "https://127.0.0.1?a=b", "https://127.0.0.1#marker",
		"https://fixture-marker@127.0.0.1", "https://127.0.0.1\\@127.0.0.1", "https://127.0.0.1\n",
	} {
		if _, _, ok := heartbeatEndpoint(input); ok {
			t.Errorf("accepted non-origin %q", input)
		}
	}
	if err := Report(t.Context(), "https://127.0.0.1#fixture-marker", &tls.Config{}, nodeID, Offer{}); err != errOrigin {
		t.Fatalf("origin error is not redacted: %v", err)
	}
}
