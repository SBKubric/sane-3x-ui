// Package neutral sends an opt-in CH pending heartbeat to the local lab.
package neutral

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"time"
)

// Offer declares support using CT CapabilityOffer vocabulary. It grants no scope.
type Offer struct{ ProtocolVersions, Capabilities, Protocols []string }

type wireOffer struct {
	ProtocolVersions []string `json:"protocolVersions"`
	Capabilities     []string `json:"capabilities"`
	Protocols        []string `json:"protocols"`
}

type pendingHeartbeat struct {
	NodeID string    `json:"nodeId"`
	Offer  wireOffer `json:"offer"`
}

const (
	heartbeatPath          = "/agent/v1/heartbeat"
	maxBodyBytes           = 16 << 10
	maxResponseHeaderBytes = 16 << 10
	reportTimeout          = 5 * time.Second
)

var (
	errInput     = errors.New("neutral heartbeat: invalid report input")
	errOrigin    = errors.New("neutral heartbeat: invalid loopback HTTPS origin")
	errTLSConfig = errors.New("neutral heartbeat: invalid client TLS configuration")
	errRequest   = errors.New("neutral heartbeat: request failed")
	errResponse  = errors.New("neutral heartbeat: unexpected response")

	c0NodeID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	ctMajor  = regexp.MustCompile(`^[1-9][0-9]*$`)
	ctToken  = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)*$`)
)

// Report sends one CH PendingHeartbeatRequest. tlsConfig supplies a dedicated
// server CA pool and static client credentials, which must not be changed during
// the call. An empty 204 confirms acceptance only, not assignment or an ACK.
func Report(ctx context.Context, origin string, tlsConfig *tls.Config, nodeID string, offer Offer) error {
	if ctx == nil {
		return errInput
	}
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()

	endpoint, ip, ok := heartbeatEndpoint(origin)
	if !ok {
		return errOrigin
	}
	if !validReport(nodeID, offer) {
		return errInput
	}
	cfg, ok := clientTLS(tlsConfig, ip)
	if !ok {
		return errTLSConfig
	}

	body, err := json.Marshal(pendingHeartbeat{NodeID: nodeID, Offer: wireOffer{
		ProtocolVersions: array(offer.ProtocolVersions),
		Capabilities:     array(offer.Capabilities),
		Protocols:        array(offer.Protocols),
	}})
	if err != nil || len(body) > maxBodyBytes {
		return errInput
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return errInput
	}
	req.Header.Set("Content-Type", "application/json")
	req.Close = true
	port := req.URL.Port()
	if port == "" {
		port = "443"
	}
	return exchange(ctx, net.JoinHostPort(ip, port), cfg, req)
}

func exchange(ctx context.Context, address string, cfg *tls.Config, req *http.Request) error {
	// One direct connection to the validated literal IP. Own the stream so an
	// HTTP 204 isn't reported as successful before the peer stops sending bytes.
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return reportResult(ctx, errRequest)
	}
	var response *http.Response
	defer func() {
		// Close the socket first: closing a denial body must not drain the peer
		// or wait for a TLS shutdown write.
		_ = raw.Close()
		if response != nil {
			_ = response.Body.Close()
		}
	}()
	deadline, _ := ctx.Deadline() // Report always supplies a bounded context.
	if err := raw.SetDeadline(deadline); err != nil {
		return reportResult(ctx, errRequest)
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		return reportResult(ctx, errRequest)
	}
	if err := req.Write(conn); err != nil {
		return reportResult(ctx, errRequest)
	}

	// Use the standard HTTP parser, then read the same buffered TLS stream.
	// The extra byte lets us distinguish the header limit from real stream EOF.
	limited := &io.LimitedReader{R: conn, N: maxResponseHeaderBytes + 1}
	reader := bufio.NewReader(limited)
	response, err = http.ReadResponse(reader, req)
	if err != nil || limited.N+int64(reader.Buffered()) == 0 {
		return reportResult(ctx, errRequest)
	}
	if response.Proto != "HTTP/1.1" || response.StatusCode != http.StatusNoContent || response.Body != http.NoBody ||
		len(response.TransferEncoding) != 0 || len(response.Header.Values("Content-Length")) != 0 ||
		len(response.Header.Values("Content-Encoding")) != 0 || len(response.Header.Values("Trailer")) != 0 ||
		len(response.Trailer) != 0 {
		return reportResult(ctx, errResponse)
	}

	// A 204 has no HTTP body. Probe the stream for one byte, including data
	// delivered after header parsing, and accept only EOF before the deadline.
	limited.N = 1
	_, err = reader.ReadByte()
	switch err {
	case io.EOF:
		return reportResult(ctx, nil)
	case nil:
		return reportResult(ctx, errResponse)
	default:
		return reportResult(ctx, errRequest)
	}
}

func reportResult(ctx context.Context, fallback error) error {
	switch ctx.Err() {
	case context.Canceled:
		return context.Canceled
	case context.DeadlineExceeded:
		return context.DeadlineExceeded
	}
	// A socket deadline can fire before the context timer is scheduled.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return fallback
}

func clientTLS(credentials *tls.Config, ip string) (*tls.Config, bool) {
	if credentials == nil || credentials.InsecureSkipVerify ||
		credentials.RootCAs == nil || credentials.RootCAs.Equal(x509.NewCertPool()) ||
		len(credentials.Certificates) == 0 ||
		(credentials.ServerName != "" && credentials.ServerName != ip) ||
		credentials.MinVersion > tls.VersionTLS13 ||
		(credentials.MaxVersion != 0 && credentials.MaxVersion < tls.VersionTLS13) {
		return nil, false
	}
	for _, cert := range credentials.Certificates {
		if len(cert.Certificate) == 0 || len(cert.Certificate[0]) == 0 || cert.PrivateKey == nil {
			return nil, false
		}
	}
	// Copy only trust and identity. Never install caller callbacks, key logs,
	// alternate time, ALPN or session caching on the actual connection.
	return &tls.Config{
		ServerName:   ip,
		RootCAs:      credentials.RootCAs,
		Certificates: credentials.Certificates,
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
	}, true
}

func array(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func validReport(nodeID string, offer Offer) bool {
	if len(nodeID) != 36 || !c0NodeID.MatchString(nodeID) || len(offer.ProtocolVersions) == 0 {
		return false
	}
	// This preflight bounds validation/allocation for caller-supplied slices.
	// The exact encoded byte limit (including punctuation) is checked after Marshal.
	remaining := maxBodyBytes
	return validUnique(offer.ProtocolVersions, ctMajor.MatchString, &remaining) &&
		validUnique(offer.Capabilities, ctToken.MatchString, &remaining) &&
		validUnique(offer.Protocols, func(p string) bool { return p == "VLESS" || p == "AWG" || p == "WG" }, &remaining)
}

func validUnique(values []string, valid func(string) bool, remaining *int) bool {
	seen := make(map[string]struct{})
	for _, value := range values {
		if len(value) > *remaining-2 || !valid(value) {
			return false
		}
		*remaining -= len(value) + 2 // each value needs at least two quotes
		if _, duplicate := seen[value]; duplicate {
			return false
		}
		seen[value] = struct{}{}
	}
	return true
}

func heartbeatEndpoint(origin string) (endpoint, ip string, ok bool) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || origin != "https://"+u.Host {
		return "", "", false
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil || !addr.IsLoopback() || addr.Zone() != "" {
		return "", "", false
	}
	// Validate the full authority; Hostname strips brackets and the port.
	switch {
	case u.Host == addr.String() && addr.Is4():
	case u.Host == "["+u.Hostname()+"]" && addr.Is6():
	default:
		hostPort, err := netip.ParseAddrPort(u.Host)
		if err != nil || hostPort.Addr() != addr || hostPort.Port() == 0 {
			return "", "", false
		}
	}
	u.Path = heartbeatPath
	return u.String(), addr.String(), true
}
