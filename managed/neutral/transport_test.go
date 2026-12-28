package neutral

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestReportRefusesInvalidResponsesWithoutLeakingDetails(t *testing.T) {
	pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	for _, tc := range []struct {
		name, raw string
		want      error
	}{
		{"nonzero-204-length", "HTTP/1.1 204 No Content\r\nContent-Length: 3\r\n\r\nabc", errResponse},
		{"zero-204-length-header", "HTTP/1.1 204 No Content\r\nContent-Length: 0\r\n\r\n", errResponse},
		{"chunked-204", "HTTP/1.1 204 No Content\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n", errResponse},
		{"encoded-204", "HTTP/1.1 204 No Content\r\nContent-Encoding: gzip\r\n\r\n", errResponse},
		{"empty-200", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n", errResponse},
		{"bad-http", "HTTP/1.1 fixture-response-marker\r\n\r\n", errRequest},
		{"truncated-header", "HTTP/1.1 204 No Content\r\nFixture: fixture-response-marker", errRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			s := startServer(t, pki, nil, func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				conn, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
					t.Error(err)
					return
				}
				if _, err := rw.WriteString(tc.raw); err != nil {
					t.Error(err)
					return
				}
				if err := rw.Flush(); err != nil {
					t.Error(err)
				}
			})
			if err := Report(t.Context(), s.URL, pki.clientConfig(), nodeID, defaultOffer()); err != tc.want {
				t.Fatalf("expected redacted error %v, got %v", tc.want, err)
			}
			if n := attempts.Load(); n != 1 {
				t.Fatalf("HTTP attempts = %d, want 1", n)
			}
		})
	}
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusUpgradeRequired} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			s := startServer(t, pki, nil, func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "fixture-response-marker "+nodeID, code)
			})
			if err := Report(t.Context(), s.URL, pki.clientConfig(), nodeID, defaultOffer()); err != errResponse {
				t.Fatalf("unexpected result for denial: %v", err)
			}
		})
	}
}

func TestReportDoesNotFollowRedirectsOrUseProxy(t *testing.T) {
	pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	var otherConnections atomic.Int32
	target := startServer(t, pki, func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			otherConnections.Add(1)
		}
	}, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	t.Setenv("HTTPS_PROXY", target.URL)
	t.Setenv("HTTP_PROXY", target.URL)
	t.Setenv("NO_PROXY", "")
	// Env proxies may already bypass loopback in Go. Also poison the default
	// transport proxy to catch accidentally using the process-global transport.
	savedDefault := http.DefaultTransport
	http.DefaultTransport = unexpectedTransport{t}
	t.Cleanup(func() { http.DefaultTransport = savedDefault })

	for _, code := range []int{301, 302, 307, 308} {
		for _, location := range []string{"/different-path", target.URL + "/different-origin"} {
			t.Run(fmt.Sprintf("%d/%t", code, location[0] == '/'), func(t *testing.T) {
				var requests atomic.Int32
				s := startServer(t, pki, nil, func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if r.URL.Path != "/agent/v1/heartbeat" {
						t.Error("redirected within original origin")
						w.WriteHeader(http.StatusNoContent)
						return
					}
					http.Redirect(w, r, location, code)
				})
				if err := Report(t.Context(), s.URL, pki.clientConfig(), nodeID, defaultOffer()); err != errResponse {
					t.Fatalf("expected redacted redirect refusal, got %v", err)
				}
				if n := requests.Load(); n != 1 {
					t.Fatalf("requests made to original origin = %d, want 1", n)
				}
			})
		}
	}
	if n := otherConnections.Load(); n != 0 {
		t.Fatalf("redirect or proxy target accepted %d connections", n)
	}
}

type unexpectedTransport struct{ t *testing.T }

func (x unexpectedTransport) RoundTrip(*http.Request) (*http.Response, error) {
	x.t.Error("process-global transport was used")
	return nil, errors.New("fixture transport refusal")
}

func TestReportFailsClosedOnTLSConfigAndPeer(t *testing.T) {
	pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	other := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	badName := newPKI(t, net.IPv4(127, 0, 0, 2))
	var requests, connects atomic.Int32
	state := func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connects.Add(1)
		}
	}
	handler := func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}
	s := startServer(t, pki, state, handler)
	sBadName := startServer(t, badName, state, handler)
	for _, tc := range []struct {
		name   string
		edit   func(*tls.Config)
		want   error
		noDial bool
	}{
		{"insecure", func(c *tls.Config) { c.InsecureSkipVerify = true }, errTLSConfig, true},
		{"missing-ca", func(c *tls.Config) { c.RootCAs = nil }, errTLSConfig, true},
		{"empty-ca", func(c *tls.Config) { c.RootCAs = x509.NewCertPool() }, errTLSConfig, true},
		{"missing-client-cert", func(c *tls.Config) { c.Certificates = nil }, errTLSConfig, true},
		{"empty-client-cert", func(c *tls.Config) { c.Certificates = []tls.Certificate{{}} }, errTLSConfig, true},
		{"alternate-server-name", func(c *tls.Config) { c.ServerName = "fixture-alternate-name" }, errTLSConfig, true},
		{"tls12-only-client", func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 }, errTLSConfig, true},
		{"untrusted-server-ca", func(c *tls.Config) { c.RootCAs = other.roots }, errRequest, false},
		{"untrusted-client", func(c *tls.Config) { c.Certificates = []tls.Certificate{other.client} }, errRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := connects.Load()
			cfg := pki.clientConfig()
			tc.edit(cfg)
			if err := Report(t.Context(), s.URL, cfg, nodeID, defaultOffer()); err != tc.want {
				t.Fatalf("expected redacted TLS error %v, got %v", tc.want, err)
			}
			if tc.noDial && connects.Load() != before {
				t.Fatal("an invalid TLS configuration opened a connection")
			}
		})
	}
	if err := Report(t.Context(), sBadName.URL, badName.clientConfig(), nodeID, defaultOffer()); err != errRequest {
		t.Fatalf("expected redacted IP SAN mismatch, got %v", err)
	}
	// Confirm no fallback when the trusted server only speaks TLS 1.2.
	legacy := startServerVersion(t, pki, state, handler, tls.VersionTLS12)
	if err := Report(t.Context(), legacy.URL, pki.clientConfig(), nodeID, defaultOffer()); err != errRequest {
		t.Fatalf("expected redacted TLS version mismatch, got %v", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("invalid TLS prerequisites reached %d handlers", n)
	}
}

func TestReportIgnoresCallerTLSHooks(t *testing.T) {
	pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	s := startServer(t, pki, nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	cfg := pki.clientConfig()
	unexpected := func() error {
		t.Error("caller-controlled TLS hook was invoked")
		return errors.New("fixture hook")
	}
	cfg.VerifyPeerCertificate = func([][]byte, [][]*x509.Certificate) error { return unexpected() }
	cfg.VerifyConnection = func(tls.ConnectionState) error { return unexpected() }
	cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return nil, unexpected() }
	cfg.KeyLogWriter = unexpectedWriter{unexpected}
	cfg.Time = func() time.Time { _ = unexpected(); return time.Time{} }
	if err := Report(t.Context(), s.URL, cfg, nodeID, defaultOffer()); err != nil {
		t.Fatal(err)
	}
}

type unexpectedWriter struct{ unexpected func() error }

func (x unexpectedWriter) Write([]byte) (int, error) { return 0, x.unexpected() }

func TestReportCancellationAndDefaultDeadlineCloseSocket(t *testing.T) {
	for _, callerCancel := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancel=%t", callerCancel), func(t *testing.T) {
			pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			entered, closed := make(chan struct{}, 2), make(chan struct{}, 2)
			s := startServer(t, pki, notifyClose(closed), func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
					return
				}
				if !callerCancel {
					// The default deadline also applies after a 204 header if
					// the peer never finishes the TLS stream.
					w.WriteHeader(http.StatusNoContent)
					w.(http.Flusher).Flush()
				}
				entered <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-t.Context().Done():
				}
			})

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			done := make(chan error, 1)
			go func() { done <- Report(ctx, s.URL, pki.clientConfig(), nodeID, defaultOffer()) }()
			await(t, entered, 2*time.Second, "initial mTLS request")
			want := context.DeadlineExceeded
			if callerCancel {
				cancel(errors.New("fixture-private-cancel-cause"))
				want = context.Canceled
			}
			if err := await(t, done, 7*time.Second, "report cancellation or deadline"); err != want {
				t.Fatalf("got %v, want the redacted context error %v", err, want)
			}
			await(t, closed, 2*time.Second, "canceled connection closure")
		})
	}
}

func TestReportClosesSuccessfulAndUnreadDeniedConnections(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			closed := make(chan struct{}, 2)
			s := startServer(t, pki, notifyClose(closed), func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
					return
				}
				w.WriteHeader(status)
				if status != http.StatusNoContent {
					_, _ = io.WriteString(w, "fixture-unread-response")
					w.(http.Flusher).Flush()
					// Never voluntarily finish the denial body during the assertion.
					select {
					case <-r.Context().Done():
					case <-t.Context().Done():
					}
				}
			})
			var want error
			if status != http.StatusNoContent {
				want = errResponse
			}
			if err := Report(t.Context(), s.URL, pki.clientConfig(), nodeID, defaultOffer()); err != want {
				t.Fatalf("got %v, want %v", err, want)
			}
			await(t, closed, 2*time.Second, "response connection closure")
		})
	}
}

func defaultOffer() Offer { return Offer{ProtocolVersions: []string{"1"}} }

func notifyClose(closed chan<- struct{}) func(net.Conn, http.ConnState) {
	return func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
}

func await[T any](t *testing.T, ch <-chan T, limit time.Duration, event string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(limit):
		t.Fatalf("timed out waiting for %s", event)
		var zero T
		return zero
	}
}
