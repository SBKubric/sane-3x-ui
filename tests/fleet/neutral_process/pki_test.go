//go:build fleet_neutral_process

package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestFixtureMatchesLeafBindingAndPrivateLayout(t *testing.T) {
	f, err := generateFixture(t.TempDir())
	if err != nil {
		t.Fatal("could not generate fixture")
	}
	private := func(dir string, names ...string) {
		t.Helper()
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			t.Fatal("fixture directory is not private")
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != len(names) {
			t.Fatal("wrong number of fixture files")
		}
		for _, name := range names {
			info, err := os.Lstat(filepath.Join(dir, name))
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 64<<10 || info.Size() == 0 {
				t.Fatal("fixture has a missing, oversized or non-private file")
			}
		}
	}
	private(f.serverDir, "server.crt", "server.key", "client-ca.crt", "bindings.json")
	private(f.reportDir, "client.crt", "client.key", "server-ca.crt")
	private(f.untrustedDir, "client.crt", "client.key", "server-ca.crt")
	leaf := fixtureCert(t, f.reportDir, "client.crt")
	hash := sha256.Sum256(leaf.Raw)
	want := hex.EncodeToString(hash[:])
	var bindings []map[string]string
	if json.Unmarshal(fixtureFile(t, f.serverDir, "bindings.json"), &bindings) != nil || len(bindings) != 1 ||
		!reflect.DeepEqual(bindings[0], map[string]string{"nodeId": nodeID, "fingerprint": want, "incarnation": incarnation, "generation": generation}) ||
		f.fingerprint != want {
		t.Fatal("binding is not the exact registered leaf identity")
	}
}

func TestFixtureIsolatesTrustWithoutSuppressingUntrustedClientCertificate(t *testing.T) {
	f, err := generateFixture(t.TempDir())
	if err != nil {
		t.Fatal("could not generate fixture")
	}
	clientCA := fixtureCert(t, f.serverDir, "client-ca.crt")
	serverCA := fixtureCert(t, f.reportDir, "server-ca.crt")
	for _, ca := range []*x509.Certificate{clientCA, serverCA} {
		if !ca.IsCA || ca.CheckSignatureFrom(ca) != nil {
			t.Fatal("fixture CA is not a self-signed CA")
		}
	}
	if bytes.Equal(clientCA.RawSubjectPublicKeyInfo, serverCA.RawSubjectPublicKeyInfo) {
		t.Fatal("server and client trust reuse the same key")
	}
	for _, tc := range []struct {
		dir, name string
		ca        *x509.Certificate
		eku       x509.ExtKeyUsage
		dns       string
		wantTrust bool
	}{
		{f.serverDir, "server", serverCA, x509.ExtKeyUsageServerAuth, "127.0.0.1", true},
		{f.reportDir, "client", clientCA, x509.ExtKeyUsageClientAuth, "", true},
		{f.untrustedDir, "client", clientCA, x509.ExtKeyUsageClientAuth, "", false},
	} {
		key, rest := pem.Decode(fixtureFile(t, tc.dir, tc.name+".key"))
		if key == nil || key.Type != "PRIVATE KEY" || len(rest) != 0 {
			t.Fatal("fixture key is not a single unencrypted PKCS8 PEM block")
		}
		if _, err := x509.ParsePKCS8PrivateKey(key.Bytes); err != nil {
			t.Fatal("fixture key did not parse")
		}
		cert, err := tls.X509KeyPair(fixtureFile(t, tc.dir, tc.name+".crt"), fixtureFile(t, tc.dir, tc.name+".key"))
		if err != nil || len(cert.Certificate) != 1 {
			t.Fatal("fixture must contain only the matching signed leaf")
		}
		leaf := fixtureCert(t, tc.dir, tc.name+".crt")
		roots := x509.NewCertPool()
		roots.AddCert(tc.ca)
		_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{tc.eku}, DNSName: tc.dns})
		if (err == nil) != tc.wantTrust {
			t.Fatal("wrong trust decision for fixture leaf")
		}
		if tc.name == "client" {
			request := tls.CertificateRequestInfo{Version: tls.VersionTLS13, SignatureSchemes: []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256}, AcceptableCAs: [][]byte{clientCA.RawSubject}}
			if request.SupportsCertificate(&cert) != nil {
				t.Fatal("Go TLS would omit the client leaf instead of presenting it")
			}
		}
	}
}

func fixtureFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal("could not read fixture file")
	}
	return b
}

func fixtureCert(t *testing.T, dir, name string) *x509.Certificate {
	t.Helper()
	block, rest := pem.Decode(fixtureFile(t, dir, name))
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		t.Fatal("fixture cert isn't a single PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal("could not parse fixture certificate")
	}
	return cert
}
