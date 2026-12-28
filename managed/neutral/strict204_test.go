package neutral

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const empty204 = "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n"

func TestReportStrict204(t *testing.T) {
	pki := newPKI(t, net.IPv4(127, 0, 0, 1))
	const headerPrefix = "HTTP/1.1 204 No Content\r\nX-Fixture: "
	const headerSuffix = "\r\n\r\n"
	atLimit := headerPrefix + strings.Repeat("a", (16<<10)-len(headerPrefix)-len(headerSuffix)) + headerSuffix
	for _, tc := range []struct {
		name, raw string
		want      error
	}{
		{"empty", empty204, nil},
		{"malformed-header", "HTTP/1.1 204 No Content\r\nFixture Header Without Colon\r\n\r\n", errRequest},
		{"trailer", "HTTP/1.1 204 No Content\r\nTrailer: Foo\r\n\r\n", errResponse},
		{"http10TE", "HTTP/1.0 204 No Content\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", errResponse},
		{"extra", empty204 + "fixture-extra-byte", errResponse},
		{"header-limit", atLimit, nil},
		{"header-limit-with-extra", atLimit + "x", errResponse},
		{"header-over-limit", strings.Replace(atLimit, "X-Fixture: ", "X-Fixture: a", 1), errRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, closed := strict204Server(t, pki, func(rw *bufio.ReadWriter) {
				writeFixtureResponse(t, rw, tc.raw)
			})
			if err := Report(t.Context(), s, pki.clientConfig(), nodeID, defaultOffer()); err != tc.want {
				t.Errorf("expected %v, got %v", tc.want, err)
			}
			await(t, closed, 2*time.Second, "fixture connection close")
		})
	}
}

func TestReportStrict204WaitsForPeerCloseOrDelayedByte(t *testing.T) {
	for _, extra := range []bool{false, true} {
		name := "clean-close"
		if extra {
			name = "delayed-byte"
		}
		t.Run(name, func(t *testing.T) {
			pki := newPKI(t, net.IPv4(127, 0, 0, 1))
			flushed, finish := make(chan struct{}), make(chan struct{})
			s, closed := strict204Server(t, pki, func(rw *bufio.ReadWriter) {
				if !writeFixtureResponse(t, rw, empty204) {
					return
				}
				close(flushed)
				select {
				case <-finish:
					if extra {
						writeFixtureResponse(t, rw, "fixture-delayed-byte")
					}
				case <-t.Context().Done():
				}
			})
			done := make(chan error, 1)
			go func() { done <- Report(t.Context(), s, pki.clientConfig(), nodeID, defaultOffer()) }()
			await(t, flushed, 2*time.Second, "204 header flush")
			select {
			case err := <-done:
				t.Fatalf("reported before peer closed: %v", err)
			case <-time.After(75 * time.Millisecond):
			}
			close(finish)
			var want error
			if extra {
				want = errResponse
			}
			if got := await(t, done, 2*time.Second, "response to peer completion"); got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			await(t, closed, 2*time.Second, "fixture connection close")
		})
	}
}

func TestReportStrict204ReadAfterHeaderHonorsCancellation(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		name := "cancel"
		if deadline {
			name = "earlier-deadline"
		}
		t.Run(name, func(t *testing.T) {
			pki := newPKI(t, net.IPv4(127, 0, 0, 1))
			flushed, peerRead := make(chan struct{}), make(chan error, 1)
			s, closed := strict204Server(t, pki, func(rw *bufio.ReadWriter) {
				if !writeFixtureResponse(t, rw, empty204) {
					return
				}
				close(flushed)
				_, err := rw.ReadByte() // keep the stream open until the client closes it
				peerRead <- err
			})
			var ctx context.Context
			var cancel context.CancelFunc
			if deadline {
				ctx, cancel = context.WithTimeout(t.Context(), 500*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(t.Context())
			}
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Report(ctx, s, pki.clientConfig(), nodeID, defaultOffer()) }()
			await(t, flushed, 2*time.Second, "204 header flush")
			select {
			case err := <-done:
				t.Fatalf("reported before peer closed: %v", err)
			case <-time.After(75 * time.Millisecond):
			}
			want := context.DeadlineExceeded
			if !deadline {
				cancel()
				want = context.Canceled
			}
			if got := await(t, done, 2*time.Second, "bounded post-header read"); got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			if err := await(t, peerRead, 2*time.Second, "client connection close"); err != io.EOF {
				t.Errorf("peer read got %v, want EOF", err)
			}
			await(t, closed, 2*time.Second, "fixture connection close")
		})
	}
}

func strict204Server(t *testing.T, pki fixturePKI, write func(*bufio.ReadWriter)) (string, <-chan struct{}) {
	t.Helper()
	closed := make(chan struct{})
	var requests atomic.Int32
	s := startServer(t, pki, nil, func(w http.ResponseWriter, r *http.Request) {
		if n := requests.Add(1); n != 1 {
			t.Errorf("unexpected request number %d", n)
			return
		}
		if !r.Close {
			t.Error("request did not ask for connection close")
		}
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer close(closed)
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Error(err)
			return
		}
		write(rw)
	})
	return s.URL, closed
}

func writeFixtureResponse(t *testing.T, rw *bufio.ReadWriter, raw string) bool {
	t.Helper()
	if _, err := rw.WriteString(raw); err != nil {
		t.Error(err)
		return false
	}
	if err := rw.Flush(); err != nil {
		t.Error(err)
		return false
	}
	return true
}
