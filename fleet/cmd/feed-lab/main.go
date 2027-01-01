//go:build fleet_feed_lab

// Command feed-lab is a test-only, offline lab service for the feed endpoint.
// It is built and started only inside an isolated disposable test workflow,
// reads one strict synthetic JSON line from stdin, serves exactly the feed
// endpoint handler over ephemeral loopback TLS, and prints nothing else.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
)

const (
	maxInputBytes   = 8192
	lifetime        = 55 * time.Second
	startupBudget   = 15 * time.Second
	shutdownBudget  = 5 * time.Second
	failureMessage  = "feed-lab: failed\n"
	representation  = "fixture-cf-v1"
	errInvalidInput = "invalid input"
)

// labInput is the strict private stdin packet. Field order is the wire order.
type labInput struct {
	OwnerID        string
	TargetID       string
	SubscriptionID string
	Key            []byte
	SealKey        []byte
	Probe          string
	Now            time.Time
	Base64         bool
}

// Format redacts the value under every fmt verb.
func (labInput) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[REDACTED]")) }

type ready struct {
	Port int
	Cert []byte
}

func main() { os.Exit(run()) }

func fail() int {
	_, _ = os.Stderr.WriteString(failureMessage)
	return 1
}

func run() int {
	if !preflight() {
		return fail()
	}
	stdin := bufio.NewReaderSize(os.Stdin, maxInputBytes)
	in, err := readInput(stdin)
	if err != nil {
		return fail()
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSig()
	life, cancelLife := context.WithTimeout(sigCtx, lifetime)
	defer cancelLife()

	startCtx, cancelStart := context.WithTimeout(life, startupBudget)
	db, err := openReader(startCtx)
	cancelStart()
	if err != nil || db == nil {
		return fail()
	}
	defer db.Close()

	codec, err := pgread.NewObjectCodec(in.SealKey)
	if err != nil {
		return fail()
	}
	fixedNow := in.Now
	scope := catalog.Scope{OwnerID: in.OwnerID, TargetID: in.TargetID}
	sub := in.SubscriptionID
	newCfg := func(rep string, b64 bool) pgread.EndpointConfig {
		return pgread.EndpointConfig{
			DB:    db,
			Key:   in.Key,
			Probe: in.Probe,
			Authorize: func(_ context.Context, a catalog.Action, id string) (catalog.Scope, error) {
				if a != catalog.ReadSubscription || id != sub {
					return catalog.Scope{}, errors.New(errInvalidInput)
				}
				return scope, nil
			},
			Source:         pgread.CheckpointOwner(func() time.Time { return fixedNow }, func(context.Context) bool { return true }),
			Object:         codec.StoredObject(),
			Now:            func() time.Time { return fixedNow },
			Representation: rep,
			EncodeBase64:   b64,
		}
	}
	listHandler, err := pgread.NewEndpoint(newCfg(representation, in.Base64))
	if err != nil || listHandler == nil {
		return fail()
	}
	configHandler, err := pgread.NewJSONEndpoint(newCfg(handoff.JSONRepresentation, false))
	if err != nil || configHandler == nil {
		return fail()
	}
	handler := labRoutes(listHandler, configHandler)

	certDER, tlsCfg, err := ephemeralTLS()
	if err != nil {
		return fail()
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fail()
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		_ = ln.Close()
		return fail()
	}
	srv := &http.Server{
		Handler:           handler,
		TLSConfig:         tlsCfg,
		TLSNextProto:      map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(tls.NewListener(ln, tlsCfg)) }()

	// Stdin EOF (or any read failure) after startup requests shutdown.
	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		_, _ = io.Copy(io.Discard, io.LimitReader(stdin, 1<<20))
	}()

	msg, err := json.Marshal(ready{Port: addr.Port, Cert: certDER})
	if err != nil {
		shutdown(srv, serveDone)
		return fail()
	}
	if _, err := os.Stdout.Write(append(msg, '\n')); err != nil {
		shutdown(srv, serveDone)
		return fail()
	}

	code := 0
	select {
	case <-stdinDone:
	case <-sigCtx.Done():
	case <-life.Done():
		code = 1 // bounded lifetime exceeded
	case <-serveDone:
		// Serve returned before a shutdown request: runtime failure.
		_ = srv.Close()
		code = 1
		serveDone = nil
	}
	if serveDone != nil {
		if !shutdown(srv, serveDone) {
			code = 1
		}
	}
	if code != 0 {
		return fail()
	}
	return 0
}

// labRoutes dispatches strictly by fixed path prefix: /sub/ to list and /json/
// to config. It is not a ServeMux: no redirects, no cleaning, no request
// mutation and no fallback between handlers. Path validation beyond the prefix
// is left to the handlers. Everything else is a bodyless private 404.
func labRoutes(list, config http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r != nil && r.URL != nil {
			switch {
			case strings.HasPrefix(r.URL.Path, "/sub/"):
				list.ServeHTTP(w, r)
				return
			case strings.HasPrefix(r.URL.Path, "/json/"):
				config.ServeHTTP(w, r)
				return
			}
		}
		h := w.Header()
		h.Set("Cache-Control", "no-store, private")
		w.WriteHeader(http.StatusNotFound)
	})
}

// shutdown stops the server within a bounded time and joins the Serve goroutine.
func shutdown(srv *http.Server, serveDone <-chan error) bool {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer cancel()
	ok := srv.Shutdown(ctx) == nil
	if !ok {
		_ = srv.Close()
	}
	select {
	case err := <-serveDone:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			ok = false
		}
	case <-time.After(shutdownBudget):
		ok = false
	}
	return ok
}

// preflight checks the fixed process environment before any input or output.
func preflight() bool {
	if len(os.Args) != 1 || runtime.GOOS != "linux" {
		return false
	}
	if os.Getenv("FLEET_FEED_LAB") != "yes" {
		return false
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		u := strings.ToUpper(k)
		switch {
		case u == "HTTP_PROXY", u == "HTTPS_PROXY", u == "ALL_PROXY", u == "NO_PROXY",
			u == "GODEBUG", u == "LIBPQ_DEBUG", strings.HasPrefix(u, "PG"):
			return false
		}
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, i := range ifs {
		if i.Flags&net.FlagUp != 0 && i.Flags&net.FlagLoopback == 0 {
			return false
		}
	}
	return true
}

// readInput reads exactly one private compact JSON line (at most 8192 bytes
// including the newline) and validates it. It never reads past the newline
// and never includes input values in errors.
func readInput(r *bufio.Reader) (labInput, error) {
	bad := errors.New(errInvalidInput)
	if r == nil {
		return labInput{}, bad
	}
	line := make([]byte, 0, 512)
	for {
		b, err := r.ReadByte()
		if err != nil {
			return labInput{}, bad // EOF before newline or read failure
		}
		if len(line)+1 > maxInputBytes {
			return labInput{}, bad
		}
		if b == '\n' {
			break
		}
		line = append(line, b)
	}
	if len(line) == 0 {
		return labInput{}, bad
	}
	var in labInput
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return labInput{}, bad
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return labInput{}, bad
	}
	// The line must be exactly the compact, ordered encoding: this rejects
	// duplicate, missing, case-aliased, whitespace and non-canonical fields.
	canon, err := json.Marshal(in)
	if err != nil || !bytes.Equal(canon, line) {
		return labInput{}, bad
	}
	if !validUUID(in.OwnerID) || !validUUID(in.TargetID) || !validUUID(in.SubscriptionID) ||
		in.OwnerID == in.TargetID || in.OwnerID == in.SubscriptionID || in.TargetID == in.SubscriptionID {
		return labInput{}, bad
	}
	if len(in.Key) != 32 || len(in.SealKey) != 32 || allZero(in.Key) || allZero(in.SealKey) ||
		bytes.Equal(in.Key, in.SealKey) {
		return labInput{}, bad
	}
	if in.Probe == "" {
		return labInput{}, bad
	}
	if in.Now.IsZero() || in.Now.Location() != time.UTC || in.Now.Unix() <= 0 {
		return labInput{}, bad
	}
	return in, nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// validUUID accepts only the canonical lowercase 8-4-4-4-12 form.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return true
}

// ephemeralTLS creates a fresh self-signed loopback certificate; the private
// key never leaves memory.
func ephemeralTLS() ([]byte, *tls.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "feed-lab"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(5 * time.Minute),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
	return der, cfg, nil
}
