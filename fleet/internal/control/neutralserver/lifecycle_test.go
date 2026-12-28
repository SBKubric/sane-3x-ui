package neutralserver_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/neutralserver"
)

func TestServeDrainsAnActiveRequestOnCancellation(t *testing.T) {
	pki := newTestPKI(t)
	cfg, err := neutralserver.ServerTLS(pki.server, pki.clientRoots)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	ln, cancel, wait := startServer(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer closeIfOpen(release)
	conn := sendRequest(t, ln, pki.clientConfig(), "GET / HTTP/1.1\r\nHost: %s\r\n\r\n")
	waitSignal(t, started, "request did not enter the handler")
	cancel()
	close(release)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("active request was not drained: %s", resp.Status)
	}
	if err := wait(); err != nil {
		t.Fatalf("orderly cancellation: %v", err)
	}
	assertListenerClosed(t, ln)
}

func TestServeForcesShutdownOfStalledRequest(t *testing.T) {
	pki := newTestPKI(t)
	cfg, err := neutralserver.ServerTLS(pki.server, pki.clientRoots)
	if err != nil {
		t.Fatal(err)
	}
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ln, cancel, wait := startServer(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-release:
		}
	}))
	defer close(release)
	// Leave the body unread and incomplete, so no peer-EOF watcher can
	// stand in for the server canceling the handler's request context.
	conn := sendRequest(t, ln, pki.clientConfig(), "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: 1\r\n\r\n")
	waitSignal(t, started, "request did not enter the handler")
	cancel()
	if err := wait(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("forced shutdown did not report its deadline: %v", err)
	}
	waitSignal(t, canceled, "forced shutdown did not cancel the stalled handler's context")
	if _, err := http.ReadResponse(bufio.NewReader(conn), nil); err == nil {
		t.Fatal("active connection survived forced shutdown")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("client read timed out rather than the server closing the active connection")
	}
	assertListenerClosed(t, ln)
}

func TestServeRejectsListenerWrapperAndClosesIt(t *testing.T) {
	pki := newTestPKI(t)
	cfg, err := neutralserver.ServerTLS(pki.server, pki.clientRoots)
	if err != nil {
		t.Fatal(err)
	}
	ln := loopbackListener(t)
	// A wrapper's Addr is not proof of what socket Accept will actually use.
	wrapper := struct{ net.Listener }{ln}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := neutralserver.Serve(ctx, wrapper, cfg, http.NewServeMux()); err == nil {
		t.Fatal("wrapper was accepted")
	}
	assertListenerClosed(t, ln)
}

func TestServeHandlerCannotTakeOverConnection(t *testing.T) {
	pki := newTestPKI(t)
	cfg, err := neutralserver.ServerTLS(pki.server, pki.clientRoots)
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := runServer(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, ok := w.(http.Hijacker); ok {
			t.Error("handler could hijack the connection and escape the server lifecycle")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	resp, err := testClient(t, pki.clientConfig()).Get("https://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("direct request got %s", resp.Status)
	}
}

func TestServeRejectsOversizeHeaders(t *testing.T) {
	pki := newTestPKI(t)
	cfg, err := neutralserver.ServerTLS(pki.server, pki.clientRoots)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	ln, _ := runServer(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	// This is greater than the configured limit plus net/http's buffer slop.
	conn := sendRequest(t, ln, pki.clientConfig(), "GET / HTTP/1.1\r\nHost: %s\r\nX-Synthetic: "+strings.Repeat("a", 32<<10)+"\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge || calls.Load() != 0 {
		t.Fatalf("oversized request got %s and reached the handler %d times", resp.Status, calls.Load())
	}
}

func sendRequest(t *testing.T, ln net.Listener, cfg *tls.Config, format string) *tls.Conn {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: testTimeout}, "tcp", ln.Addr().String(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, format, ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
	return conn
}

func waitSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(testTimeout):
		t.Fatal(message)
	}
}

func closeIfOpen(signal chan struct{}) {
	select {
	case <-signal:
	default:
		close(signal)
	}
}
