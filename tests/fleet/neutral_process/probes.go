//go:build fleet_neutral_process

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const probeTimeout = 5 * time.Second

// This is a separate denial oracle, not the reporter. The reporter deliberately
// does not expose whether its request reached the server or why it was denied.
func expectHTTPDenial(ctx context.Context, origin string, cfg *tls.Config, node string, status int, code string) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	transport := &http.Transport{
		TLSClientConfig: cfg, DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	body := `{"nodeId":"` + node + `","offer":{"protocolVersions":["1"],"capabilities":[],"protocols":[]}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/agent/v1/heartbeat", strings.NewReader(body))
	if err != nil {
		return errors.New("could not construct HTTP denial probe")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("expected an application denial over verified mTLS; no HTTP response")
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		return errors.New("unexpected HTTP status " + strconv.Itoa(resp.StatusCode) + "; expected " + strconv.Itoa(status))
	}
	const maxDenial = 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDenial+1))
	if err != nil || len(data) > maxDenial {
		return errors.New("application denial body was not readable within limits")
	}
	var payload struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable *bool  `json:"retryable"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&payload) != nil || decoder.Decode(new(any)) != io.EOF ||
		payload.Code != code || payload.Message == "" || payload.Retryable == nil || *payload.Retryable {
		return errors.New("application denial did not carry the expected non-retryable code " + code)
	}
	return nil
}

func expectUntrustedClientAlert(ctx context.Context, origin string, cfg *tls.Config) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp4", strings.TrimPrefix(origin, "https://"))
	if err != nil {
		return errors.New("untrusted-client probe could not connect to fleet")
	}
	defer raw.Close()
	deadline, _ := ctx.Deadline()
	if raw.SetDeadline(deadline) != nil {
		return errors.New("could not set untrusted-client probe deadline")
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	tlsConn := tls.Client(raw, cfg)
	err = tlsConn.HandshakeContext(ctx)
	if err == nil {
		// With TLS 1.3 the client may finish its side before the server verifies
		// the client leaf. Read its alert without issuing an HTTP request.
		var one [1]byte
		_, err = tlsConn.Read(one[:])
	}
	var remote *net.OpError
	// Go's TLS-over-TCP alert type is internal; do not mistake a local
	// certificate verification failure, EOF or timeout for refusal by fleet.
	if !errors.As(err, &remote) || remote.Op != "remote error" || remote.Err == nil || remote.Err.Error() != "tls: unknown certificate authority" {
		return errors.New("fleet did not send the expected TLS unknown-CA alert for the presented leaf")
	}
	return nil
}

func expectListenerClosed(origin string) error {
	// Use a fresh independent deadline even if the run has been canceled.
	conn, err := net.DialTimeout("tcp4", strings.TrimPrefix(origin, "https://"), time.Second)
	if err == nil {
		_ = conn.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return errors.New("fleet loopback port did not refuse a fresh connection after SIGTERM")
	}
	return nil
}
