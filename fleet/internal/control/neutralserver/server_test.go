package neutralserver_test

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/neutralserver"
)

func TestServeRequiresVerifiedTLS13Client(t *testing.T) {
	pki := newTestPKI(t)
	cfg, err := neutralserver.ServerTLS(pki.server, pki.clientRoots)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	ln, _ := runServer(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || len(r.TLS.VerifiedChains) == 0 ||
			!r.TLS.VerifiedChains[0][0].Equal(pki.client.Leaf) {
			t.Error("handler did not receive the verified TLS 1.3 client identity")
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	t.Run("verified client", func(t *testing.T) {
		resp, err := testClient(t, pki.clientConfig()).Get("https://" + ln.Addr().String() + "/")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || resp.TLS.Version != tls.VersionTLS13 {
			t.Fatalf("expected TLS 1.3 and 204, got %#v", resp.Status)
		}
	})

	for _, tc := range []struct {
		name   string
		change func(*tls.Config)
	}{
		{"missing client certificate", func(c *tls.Config) { c.Certificates = nil }},
		{"untrusted client certificate", func(c *tls.Config) {
			c.Certificates = nil
			// Force presentation even though the server does not advertise this CA.
			c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &pki.foreign, nil
			}
		}},
		{"TLS 1.2", func(c *tls.Config) {
			c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientCfg := pki.clientConfig()
			tc.change(clientCfg)
			resp, err := testClient(t, clientCfg).Get("https://" + ln.Addr().String() + "/")
			if resp != nil {
				resp.Body.Close()
			}
			if err == nil {
				t.Fatal("ineligible connection reached HTTP")
			}
		})
	}

	t.Run("plaintext", func(t *testing.T) {
		resp, err := testClient(t, nil).Get("http://" + ln.Addr().String() + "/")
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil && resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected plaintext refusal, got %s", resp.Status)
		}
	})
	if n := calls.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want exactly one verified call", n)
	}
}

func TestServerTLSRejectsIncompleteIdentity(t *testing.T) {
	pki := newTestPKI(t)
	missingKey, invalidDER, wrongKey := pki.server, pki.server, pki.server
	missingKey.PrivateKey = nil
	invalidDER.Certificate = [][]byte{{1}}
	wrongKey.PrivateKey = pki.client.PrivateKey
	for _, tc := range []struct {
		name string
		cert tls.Certificate
		pool *x509.CertPool
	}{
		{"missing certificate", tls.Certificate{}, pki.clientRoots},
		{"missing private key", missingKey, pki.clientRoots},
		{"invalid certificate DER", invalidDER, pki.clientRoots},
		{"wrong private key", wrongKey, pki.clientRoots},
		{"missing client roots", pki.server, nil},
		{"empty client roots", pki.server, x509.NewCertPool()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if cfg, err := neutralserver.ServerTLS(tc.cert, tc.pool); cfg != nil || err == nil {
				t.Fatal("incomplete identity was accepted")
			}
		})
	}
}

func TestServeRejectsUnsafeConfigAndClosesListener(t *testing.T) {
	pki := newTestPKI(t)
	for _, tc := range []struct {
		name   string
		change func(*tls.Config, http.Handler) (*tls.Config, http.Handler)
	}{
		{"nil TLS config", func(_ *tls.Config, h http.Handler) (*tls.Config, http.Handler) { return nil, h }},
		{"no server certificate", func(c *tls.Config, h http.Handler) (*tls.Config, http.Handler) {
			c.Certificates = nil
			return c, h
		}},
		{"empty client roots", func(c *tls.Config, h http.Handler) (*tls.Config, http.Handler) {
			c.ClientCAs = x509.NewCertPool()
			return c, h
		}},
		{"client cert without verification", func(c *tls.Config, h http.Handler) (*tls.Config, http.Handler) {
			c.ClientAuth = tls.RequireAnyClientCert
			return c, h
		}},
		{"TLS 1.2 minimum", func(c *tls.Config, h http.Handler) (*tls.Config, http.Handler) {
			c.MinVersion = tls.VersionTLS12
			return c, h
		}},
		{"TLS 1.2 maximum", func(c *tls.Config, h http.Handler) (*tls.Config, http.Handler) {
			c.MaxVersion = tls.VersionTLS12
			return c, h
		}},
		{"dynamic TLS policy", func(c *tls.Config, h http.Handler) (*tls.Config, http.Handler) {
			c.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) { return nil, nil }
			return c, h
		}},
		{"nil handler", func(c *tls.Config, _ http.Handler) (*tls.Config, http.Handler) { return c, nil }},
		{"nil handler function", func(c *tls.Config, _ http.Handler) (*tls.Config, http.Handler) {
			return c, http.HandlerFunc(nil)
		}},
		{"default mux", func(c *tls.Config, _ http.Handler) (*tls.Config, http.Handler) {
			return c, http.DefaultServeMux
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln := loopbackListener(t)
			cfg, err := neutralserver.ServerTLS(pki.server, pki.clientRoots)
			if err != nil {
				t.Fatal(err)
			}
			cfg, h := tc.change(cfg, http.NewServeMux())
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := neutralserver.Serve(ctx, ln, cfg, h); err == nil {
				t.Fatal("expected startup rejection, not orderly shutdown")
			}
			assertListenerClosed(t, ln)
		})
	}
}

func assertListenerClosed(t *testing.T, ln net.Listener) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), testTimeout)
	if err == nil {
		conn.Close()
		t.Fatal("listener remained open")
	}
}

func TestServeDoesNotForwardProxyAuthority(t *testing.T) {
	pki := newTestPKI(t)
	cfg, err := neutralserver.ServerTLS(pki.server, pki.clientRoots)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	ln, _ := runServer(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		for _, key := range []string{"Forwarded", "X-Forwarded-Host", "X-Forwarded-Client-Cert", "X-Real-IP"} {
			if r.Header.Get(key) != "" {
				t.Errorf("handler received proxy authority header %s", key)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	req, err := http.NewRequest(http.MethodGet, "https://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Forwarded", "host=synthetic.invalid;proto=https")
	req.Header.Set("X-Forwarded-Host", "synthetic.invalid")
	req.Header.Set("X-Forwarded-Client-Cert", "synthetic")
	req.Header.Set("X-Real-IP", "192.0.2.1")
	resp, err := testClient(t, pki.clientConfig()).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected the direct handler's response, got %s", resp.Status)
	}

	for _, line := range []string{"GET https://synthetic.invalid/ HTTP/1.1", "CONNECT synthetic.invalid:443 HTTP/1.1"} {
		t.Run(line, func(t *testing.T) {
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: testTimeout}, "tcp", ln.Addr().String(), pki.clientConfig())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "%s\r\nHost: synthetic.invalid\r\nConnection: close\r\n\r\n", line); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("proxy request got %s", resp.Status)
			}
		})
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want one direct request", n)
	}
}

const testTimeout = 5 * time.Second

func loopbackListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func startServer(t *testing.T, cfg *tls.Config, handler http.Handler) (net.Listener, context.CancelFunc, func() error) {
	t.Helper()
	ln := loopbackListener(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = neutralserver.Serve(ctx, ln, cfg, handler)
	}()
	wait := func() error {
		t.Helper()
		select {
		case <-done:
			return err
		case <-time.After(testTimeout):
			t.Fatal("Serve did not stop after cancellation")
			return nil
		}
	}
	t.Cleanup(func() { cancel(); _ = wait() })
	return ln, cancel, wait
}

func runServer(t *testing.T, cfg *tls.Config, handler http.Handler) (net.Listener, func() error) {
	t.Helper()
	ln, cancel, wait := startServer(t, cfg, handler)
	stop := func() error { cancel(); return wait() }
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Errorf("unexpected shutdown error: %v", err)
		}
	})
	return ln, stop
}

func testClient(t *testing.T, cfg *tls.Config) *http.Client {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: cfg}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: testTimeout}
}

type testPKI struct {
	server, client, foreign  tls.Certificate
	serverRoots, clientRoots *x509.CertPool
}

func (p testPKI) clientConfig() *tls.Config {
	return &tls.Config{RootCAs: p.serverRoots, Certificates: []tls.Certificate{p.client}, MinVersion: tls.VersionTLS13}
}

func newTestPKI(t *testing.T) testPKI {
	t.Helper()
	now := time.Now()
	issue := func(serial int64, usage x509.ExtKeyUsage, parent tls.Certificate) tls.Certificate {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "neutralserver synthetic fixture"},
			NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true,
		}
		if parent.Leaf == nil {
			template.IsCA = true
			template.KeyUsage = x509.KeyUsageCertSign
			parent = tls.Certificate{Leaf: template, PrivateKey: key}
		} else {
			template.KeyUsage = x509.KeyUsageDigitalSignature
			template.ExtKeyUsage = []x509.ExtKeyUsage{usage}
			if usage == x509.ExtKeyUsageServerAuth {
				template.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
			}
		}
		der, err := x509.CreateCertificate(rand.Reader, template, parent.Leaf, pub, parent.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
	}
	serverCA := issue(1, 0, tls.Certificate{})
	clientCA := issue(2, 0, tls.Certificate{})
	foreignCA := issue(3, 0, tls.Certificate{})
	serverRoots, clientRoots := x509.NewCertPool(), x509.NewCertPool()
	serverRoots.AddCert(serverCA.Leaf)
	clientRoots.AddCert(clientCA.Leaf)
	return testPKI{
		server: issue(4, x509.ExtKeyUsageServerAuth, serverCA), client: issue(5, x509.ExtKeyUsageClientAuth, clientCA),
		foreign: issue(6, x509.ExtKeyUsageClientAuth, foreignCA), serverRoots: serverRoots, clientRoots: clientRoots,
	}
}
