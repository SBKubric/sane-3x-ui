package neutral

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const nodeID = "d0000000-0000-4000-8000-000000000003"

func TestReportSendsClosedPendingHeartbeat(t *testing.T) {
	pki := newPKI(t, net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	const body = `{"nodeId":"` + nodeID + `","offer":{"protocolVersions":["1"],"capabilities":[],"protocols":[]}}`
	server := startServer(t, pki, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.RequestURI != "/agent/v1/heartbeat" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: %s %s, content type %q", r.Method, r.RequestURI, r.Header.Get("Content-Type"))
		}
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || len(r.TLS.VerifiedChains) != 1 ||
			!r.TLS.VerifiedChains[0][0].Equal(pki.client.Leaf) {
			t.Error("request did not carry the verified TLS 1.3 client identity")
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Content-Encoding") != "" {
			t.Error("request carried unexpected headers")
		}
		got, err := io.ReadAll(io.LimitReader(r.Body, 16<<10+1))
		if err != nil || string(got) != body {
			t.Errorf("pending heartbeat body = %q, err = %v", got, err)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	if err := Report(t.Context(), server.URL, pki.clientConfig(), nodeID,
		Offer{ProtocolVersions: []string{"1"}}); err != nil {
		t.Fatal(err)
	}
}

type fixturePKI struct {
	roots          *x509.CertPool
	server, client tls.Certificate
}

func (p fixturePKI) clientConfig() *tls.Config {
	return &tls.Config{RootCAs: p.roots, Certificates: []tls.Certificate{p.client}}
}

func startServer(t *testing.T, p fixturePKI, state func(net.Conn, http.ConnState), handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return startServerVersion(t, p, state, handler, tls.VersionTLS13)
}

func startServerVersion(t *testing.T, p fixturePKI, state func(net.Conn, http.ConnState), handler http.HandlerFunc, version uint16) *httptest.Server {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &httptest.Server{
		Listener: ln,
		Config: &http.Server{
			Handler:           handler,
			ConnState:         state,
			ReadHeaderTimeout: 2 * time.Second,
			ErrorLog:          log.New(io.Discard, "", 0),
		},
		TLS: &tls.Config{
			MinVersion:   version,
			MaxVersion:   version,
			Certificates: []tls.Certificate{p.server},
			ClientCAs:    p.roots,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		},
	}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func newPKI(t *testing.T, serverIPs ...net.IP) fixturePKI {
	t.Helper()
	now := time.Now()
	template := func(serial int64, name string) x509.Certificate {
		return x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		}
	}
	caTemplate := template(1, "fixture-ca")
	caTemplate.BasicConstraintsValid, caTemplate.IsCA = true, true
	caTemplate.KeyUsage = x509.KeyUsageCertSign
	ca := issue(t, caTemplate, nil, nil)
	roots := x509.NewCertPool()
	roots.AddCert(ca.Leaf)

	server := template(2, "fixture-server")
	server.IPAddresses, server.ExtKeyUsage = serverIPs, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	client := template(3, "fixture-client")
	client.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	return fixturePKI{
		roots: roots, server: issue(t, server, ca.Leaf, ca.PrivateKey),
		client: issue(t, client, ca.Leaf, ca.PrivateKey),
	}
}

func issue(t *testing.T, template x509.Certificate, issuer *x509.Certificate, issuerKey any) tls.Certificate {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if issuer == nil {
		issuer, issuerKey = &template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, issuer, pub, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}
