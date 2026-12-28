// Package neutralserver owns the loopback mTLS lifecycle, not agent identity or routing.
package neutralserver

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const shutdownTimeout = time.Second

var (
	errListener = errors.New("neutral server requires an explicit TCP loopback listener")
	errConfig   = errors.New("neutral server requires TLS 1.3, a server certificate and a dedicated client CA pool")
	errHandler  = errors.New("neutral server requires an explicit handler")
	errServe    = errors.New("neutral server stopped unexpectedly")
)

// ServerTLS returns a static TLS 1.3 configuration for mutual authentication.
// clients must be a dedicated pool containing only the intended client roots.
// The private signer must remain safe for concurrent use.
func ServerTLS(cert tls.Certificate, clients *x509.CertPool) (*tls.Config, error) {
	return strictTLS([]tls.Certificate{cert}, clients)
}

func strictTLS(certs []tls.Certificate, clients *x509.CertPool) (*tls.Config, error) {
	if len(certs) == 0 || clients == nil || len(clients.Subjects()) == 0 {
		return nil, errConfig
	}
	staticCerts := make([]tls.Certificate, len(certs))
	for i, cert := range certs {
		signer, ok := cert.PrivateKey.(crypto.Signer)
		if !ok || isNil(signer) || len(cert.Certificate) == 0 {
			return nil, errConfig
		}
		cert.Certificate = copyBytes(cert.Certificate)
		for j, der := range cert.Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, errConfig
			}
			if j == 0 {
				cert.Leaf = parsed
			}
		}
		key, ok := cert.Leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
		if !ok || !key.Equal(signer.Public()) {
			return nil, errConfig
		}
		cert.OCSPStaple = bytes.Clone(cert.OCSPStaple)
		cert.SignedCertificateTimestamps = copyBytes(cert.SignedCertificateTimestamps)
		cert.SupportedSignatureAlgorithms = slices.Clone(cert.SupportedSignatureAlgorithms)
		staticCerts[i] = cert
	}
	return &tls.Config{
		Certificates:           staticCerts,
		ClientCAs:              clients.Clone(),
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}, nil
}

func copyBytes(items [][]byte) [][]byte {
	out := slices.Clone(items)
	for i := range out {
		out[i] = bytes.Clone(out[i])
	}
	return out
}

func isNil(value any) bool {
	switch v := reflect.ValueOf(value); v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// Serve takes ownership of ln even when it rejects the inputs. It returns nil
// after orderly cancellation, or a deadline error after forced shutdown.
func Serve(ctx context.Context, ln net.Listener, cfg *tls.Config, handler http.Handler) error {
	if isNil(ln) {
		return errListener
	}
	defer ln.Close()
	tcp, isTCP := ln.(*net.TCPListener)
	if !isTCP {
		return errListener
	}
	addr, ok := tcp.Addr().(*net.TCPAddr)
	if !ok || addr == nil || addr.Port <= 0 || !addr.IP.IsLoopback() {
		return errListener
	}
	if mux, _ := handler.(*http.ServeMux); isNil(handler) || (mux != nil && mux == http.DefaultServeMux) {
		return errHandler
	}
	// Build the policy from static inputs. Do not silently drop hooks that
	// might change the TLS configuration or add an authorization check.
	if cfg == nil || cfg.ClientAuth != tls.RequireAndVerifyClientCert || cfg.MinVersion != tls.VersionTLS13 ||
		(cfg.MaxVersion != 0 && cfg.MaxVersion != tls.VersionTLS13) || cfg.GetConfigForClient != nil ||
		cfg.GetCertificate != nil || cfg.VerifyPeerCertificate != nil || cfg.VerifyConnection != nil ||
		cfg.KeyLogWriter != nil || cfg.InsecureSkipVerify {
		return errConfig
	}
	tlsCfg, err := strictTLS(cfg.Certificates, cfg.ClientCAs)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}

	// Let active requests drain before canceling their contexts. Cancel even
	// a stalled handler whose unread body prevents EOF detection by net/http.
	requests, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRequests()
	var sockets sync.Map
	var forcing atomic.Bool
	forceClose := func() {
		forcing.Store(true)
		sockets.Range(func(socket, _ any) bool {
			_ = socket.(net.Conn).Close()
			return true
		})
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv := &http.Server{
		Handler:     directRequests(handler),
		TLSConfig:   tlsCfg,
		Protocols:   protocols,
		BaseContext: func(net.Listener) context.Context { return requests },
		ConnState: func(conn net.Conn, state http.ConnState) {
			// ServeTLS owns the TLS wrapper. Keep the underlying socket so a
			// forced close never waits for a peer to read a TLS close alert.
			socket := conn.(*tls.Conn).NetConn()
			switch state {
			case http.StateNew:
				sockets.Store(socket, struct{}{})
				if forcing.Load() {
					_ = socket.Close()
				}
			case http.StateClosed:
				sockets.Delete(socket)
			}
		},
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            3 * time.Second,
		ReadTimeout:                  5 * time.Second,
		WriteTimeout:                 5 * time.Second,
		IdleTimeout:                  10 * time.Second,
		MaxHeaderBytes:               16 << 10,
		ErrorLog:                     log.New(io.Discard, "", 0),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.ServeTLS(tcp, "", "")
	}()
	select {
	case <-done:
		forceClose()
		_ = srv.Close()
		return errServe
	case <-ctx.Done():
		// Use a fresh deadline; ctx is already canceled. On expiry force the
		// server's connections closed instead of leaving them running.
		grace, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		forced := make(chan struct{})
		stopForce := context.AfterFunc(grace, func() {
			forceClose()
			close(forced)
		})
		err := srv.Shutdown(grace)
		if !stopForce() {
			<-forced
			err = grace.Err()
		}
		if err != nil {
			forceClose()
			_ = srv.Close()
			if !errors.Is(err, context.DeadlineExceeded) {
				err = errServe
			}
		}
		<-done
		return err
	}
}

func directRequests(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect || r.URL.IsAbs() || !strings.HasPrefix(r.RequestURI, "/") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Only the direct TLS peer is authenticated. Do not pass synthetic
		// proxy identity, scheme or host to the application handler.
		for key := range r.Header {
			name := strings.ToLower(key)
			if name == "forwarded" || name == "x-real-ip" || strings.HasPrefix(name, "x-forwarded-") {
				delete(r.Header, key)
			}
		}
		// Do not expose Hijacker (including via ResponseController.Unwrap):
		// net/http cannot shut down a connection once a handler takes it over.
		handler.ServeHTTP(ownedResponse{w}, r)
	})
}

type ownedResponse struct{ http.ResponseWriter }
