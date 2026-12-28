//go:build linux && !android

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const reportBody = `{"nodeId":"` + fixtureNode + `","offer":{"protocolVersions":["1"],"capabilities":[],"protocols":[]}}`

func TestExecutableReportsExactlyOnceOverMutualTLS(t *testing.T) {
	bin := buildReport(t)
	pki := newReportPKI(t)
	var proxyAttempts atomic.Int32
	proxy := startReportServer(t, pki, &proxyAttempts, http.NotFoundHandler())
	env := []string{"HTTPS_PROXY=" + proxy, "HTTP_PROXY=" + proxy, "ALL_PROXY=" + proxy, "NO_PROXY="}

	for _, tc := range []struct {
		name, stdout, stderr string
		status, code         int
		mutate               func(*testing.T, string)
		wantRequests         int32
	}{
		{name: "accepted", status: http.StatusNoContent, code: 0, stdout: "ACCEPTED\n", wantRequests: 1},
		{name: "denied", status: http.StatusForbidden, code: 1, stderr: "fleet-report: report failed\n", wantRequests: 1},
		{name: "redirect", status: http.StatusTemporaryRedirect, code: 1, stderr: "fleet-report: report failed\n", wantRequests: 1},
		{name: "invalid-204-framing", status: http.StatusNoContent, code: 1, stderr: "fleet-report: report failed\n", wantRequests: 1},
		{name: "untrusted-server", code: 1, stderr: "fleet-report: report failed\n", mutate: func(t *testing.T, dir string) {
			other := newReportPKI(t)
			writeFixture(t, dir, "server-ca.crt", other.serverCA.pem, 0600)
		}},
		{name: "untrusted-client", code: 1, stderr: "fleet-report: report failed\n", mutate: func(t *testing.T, dir string) {
			other := newReportPKI(t)
			writeFixture(t, dir, "client.crt", other.client.pem, 0600)
			writeFixture(t, dir, "client.key", other.client.keyPEM, 0600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use a clean credential directory for every request.
			dir := pki.writeClientFiles(t)
			if tc.mutate != nil {
				tc.mutate(t, dir)
			}
			var attempts, requests atomic.Int32
			origin := startReportServer(t, pki, &attempts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				b, err := io.ReadAll(io.LimitReader(r.Body, 1024))
				if err != nil || string(b) != reportBody || r.Method != http.MethodPost || r.RequestURI != "/agent/v1/heartbeat" ||
					!r.Close || r.Header.Get("Content-Type") != "application/json" {
					t.Error("unexpected heartbeat request")
				}
				if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || len(r.TLS.VerifiedChains) != 1 ||
					!bytes.Equal(r.TLS.VerifiedChains[0][0].Raw, pki.client.cert.Raw) {
					t.Error("unexpected verified peer")
				}
				if tc.status == http.StatusTemporaryRedirect {
					http.Redirect(w, r, proxy+"/fixture-private-marker", tc.status)
					return
				}
				if tc.name == "invalid-204-framing" {
					w.Header().Set("Trailer", "X-Fixture-Trailer")
				}
				if tc.status == http.StatusNoContent {
					w.WriteHeader(tc.status)
					return
				}
				http.Error(w, "fixture-private-marker", http.StatusForbidden)
			}))
			assertReportProcess(t, bin, env, reportArgs(dir, origin), tc.code, tc.stdout, tc.stderr)
			if attempts.Load() != 1 || requests.Load() != tc.wantRequests {
				t.Fatalf("connections = %d, want 1; requests = %d, want %d", attempts.Load(), requests.Load(), tc.wantRequests)
			}
		})
	}
	if proxyAttempts.Load() != 0 {
		t.Fatal("an attempted proxy or redirect connection was made")
	}
}

func reportArgs(dir, origin string) []string {
	return []string{"--lab-dir", dir, "--origin", origin, "--node", fixtureNode}
}

type fixtureCert struct {
	cert   *x509.Certificate
	key    *ecdsa.PrivateKey
	pem    []byte
	keyPEM []byte
}

type reportPKI struct {
	serverCA, clientCA, server, client fixtureCert
}

func newReportPKI(t *testing.T) reportPKI {
	t.Helper()
	serverCA := makeReportCert(t, nil, nil)
	clientCA := makeReportCert(t, nil, nil)
	server := makeReportCert(t, &serverCA, func(c *x509.Certificate) {
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
	})
	client := makeReportCert(t, &clientCA, func(c *x509.Certificate) {
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	})
	return reportPKI{serverCA, clientCA, server, client}
}

func makeReportCert(t *testing.T, issuer *fixtureCert, edit func(*x509.Certificate)) fixtureCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal("test key generation failed")
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "fixture-leaf"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
	}
	parent, signer := template, key
	if issuer == nil {
		template.SerialNumber = big.NewInt(1)
		template.Subject.CommonName = "fixture-ca"
		template.IsCA = true
		template.BasicConstraintsValid = true
		template.KeyUsage = x509.KeyUsageCertSign
	} else {
		parent, signer = issuer.cert, issuer.key
	}
	if edit != nil {
		edit(template)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal("test certificate creation failed")
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal("test certificate parsing failed")
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal("test PKCS8 encoding failed")
	}
	return fixtureCert{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})}
}

func (p reportPKI) writeClientFiles(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "credentials")
	if os.Mkdir(dir, 0700) != nil || os.Chmod(dir, 0700) != nil {
		t.Fatal("could not create fixture credential directory")
	}
	writeFixture(t, dir, "client.crt", p.client.pem, 0400)
	writeFixture(t, dir, "client.key", p.client.keyPEM, 0600)
	writeFixture(t, dir, "server-ca.crt", p.serverCA.pem, 0400)
	return dir
}

func writeFixture(t *testing.T, dir, name string, b []byte, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal("test input replacement failed")
	}
	if err := os.WriteFile(path, b, mode); err != nil || os.Chmod(path, mode) != nil {
		t.Fatal("test input write failed")
	}
}

func startReportServer(t *testing.T, p reportPKI, attempts *atomic.Int32, handler http.Handler) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("test loopback listener failed")
	}
	roots := x509.NewCertPool()
	roots.AddCert(p.clientCA.cert)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv := &http.Server{
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{{Certificate: [][]byte{p.server.cert.Raw}, PrivateKey: p.server.key}},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    roots,
			MinVersion:   tls.VersionTLS13,
		},
		Protocols: protocols, Handler: handler, ErrorLog: log.New(io.Discard, "", 0),
		ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second,
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				attempts.Add(1)
			}
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.ServeTLS(listener, "", "")
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		_ = srv.Close()
		<-done
	})
	return "https://" + listener.Addr().String()
}
