//go:build linux && !android

package labconfig_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/labconfig"
)

func TestLoadValidLab(t *testing.T) {
	f := newFixture(t)
	dir := f.write(t)
	got, err := labconfig.Load(dir)
	if err != nil {
		t.Fatalf("valid fixture refused: %v", err)
	}
	if !slices.Equal(got.Bindings, []enrollment.Identity{f.binding}) {
		t.Fatal("binding did not round-trip")
	}
	cfg := got.TLS
	if cfg == nil || cfg.ClientAuth != tls.RequireAndVerifyClientCert ||
		cfg.MinVersion != tls.VersionTLS13 || cfg.MaxVersion != tls.VersionTLS13 || !cfg.SessionTicketsDisabled ||
		cfg.InsecureSkipVerify || cfg.GetCertificate != nil || cfg.GetConfigForClient != nil ||
		cfg.VerifyPeerCertificate != nil || cfg.VerifyConnection != nil || cfg.KeyLogWriter != nil || cfg.RootCAs != nil {
		t.Fatal("unexpected TLS policy")
	}
	if len(cfg.Certificates) != 1 || len(cfg.Certificates[0].Certificate) != 1 ||
		!cfg.Certificates[0].Leaf.Equal(f.server.cert) {
		t.Fatal("TLS policy does not contain the expected server leaf")
	}
	if cfg.ClientCAs == nil || !cfg.ClientCAs.Equal(roots(f.clientCA.cert)) {
		t.Fatal("TLS policy does not contain exactly the dedicated client CA")
	}
	for _, tc := range []struct {
		name    string
		leaf    *x509.Certificate
		trusted bool
	}{
		{"dedicated client", f.client.cert, true},
		{"foreign client", issue(t, clientTemplate(), &f.serverCA).cert, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.leaf.Verify(x509.VerifyOptions{Roots: cfg.ClientCAs, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
			if (err == nil) != tc.trusted {
				t.Fatal("unexpected client trust result")
			}
		})
	}
	if _, err := cfg.Certificates[0].Leaf.Verify(x509.VerifyOptions{Roots: roots(f.serverCA.cert), DNSName: "127.0.0.1"}); err != nil {
		t.Fatal("server leaf failed independent verification against its dedicated CA")
	}
}

const (
	nodeID      = "10000000-0000-4000-8000-000000000001"
	incarnation = "10000000-0000-4000-8000-000000000002"
)

type fixture struct {
	serverCA, server, clientCA, client credential
	binding                            enrollment.Identity
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	serverCA, clientCA := issue(t, caTemplate(1), nil), issue(t, caTemplate(2), nil)
	server, client := issue(t, serverTemplate(), &serverCA), issue(t, clientTemplate(), &clientCA)
	return fixture{serverCA, server, clientCA, client, enrollment.Identity{
		NodeID: nodeID, Incarnation: incarnation, Generation: "7",
		Fingerprint: fmt.Sprintf("%x", sha256.Sum256(client.cert.Raw)),
	}}
}

func (f fixture) write(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "lab")
	must(t, os.Mkdir(dir, 0700))
	must(t, os.Chmod(dir, 0700))
	write(t, dir, "server.crt", certPEM(f.server.cert))
	write(t, dir, "server.key", keyPEM(t, f.server.key))
	write(t, dir, "client-ca.crt", certPEM(f.clientCA.cert))
	write(t, dir, "bindings.json", []byte("["+bindingJSON(f.binding)+"]"))
	return dir
}

func write(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	path := filepath.Join(dir, name)
	must(t, os.WriteFile(path, data, 0600))
	must(t, os.Chmod(path, 0600))
}

func bindingJSON(i enrollment.Identity) string {
	return fmt.Sprintf(`{"nodeId":%q,"fingerprint":%q,"incarnation":%q,"generation":%q}`, i.NodeID, i.Fingerprint, i.Incarnation, i.Generation)
}

type credential struct {
	cert *x509.Certificate
	key  ed25519.PrivateKey
}

func issue(t *testing.T, tmpl *x509.Certificate, signer *credential) credential {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	if signer == nil {
		signer = &credential{tmpl, key}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer.cert, pub, signer.key)
	must(t, err)
	cert, err := x509.ParseCertificate(der)
	must(t, err)
	return credential{cert, key}
}

func template(serial int64) *x509.Certificate {
	now := time.Now()
	return &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: fmt.Sprintf("synthetic fixture %d", serial)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true}
}

func caTemplate(serial int64) *x509.Certificate {
	c := template(serial)
	c.IsCA, c.KeyUsage = true, x509.KeyUsageCertSign
	return c
}

func serverTemplate() *x509.Certificate {
	c := template(3)
	c.KeyUsage, c.ExtKeyUsage = x509.KeyUsageDigitalSignature, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
	return c
}

func clientTemplate() *x509.Certificate {
	c := template(4)
	c.KeyUsage, c.ExtKeyUsage = x509.KeyUsageDigitalSignature, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	return c
}

func certPEM(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

func keyPEM(t *testing.T, key ed25519.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	must(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func roots(cert *x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal("synthetic fixture setup failed")
	}
}
