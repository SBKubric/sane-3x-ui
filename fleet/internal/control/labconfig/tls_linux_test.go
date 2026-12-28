//go:build linux && !android

package labconfig_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"net"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/labconfig"
)

func TestLoadRejectsNonStrictPEM(t *testing.T) {
	f := newFixture(t)
	crt, ca, key := certPEM(f.server.cert), certPEM(f.clientCA.cert), keyPEM(t, f.server.key)
	keyBlock, _ := pem.Decode(key)
	wrap := func(typ string, der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}) }
	for _, tc := range []struct {
		name, file string
		data       []byte
	}{
		{"garbage before certificate", "server.crt", bytes.Join([][]byte{[]byte("canary\n"), crt}, nil)},
		{"garbage after key", "server.key", bytes.Join([][]byte{key, []byte("canary\n")}, nil)},
		{"malformed block before certificate", "server.crt", bytes.Join([][]byte{[]byte("-----BEGIN CERTIFICATE-----\n&&&\n-----END CERTIFICATE-----\n"), crt}, nil)},
		{"corrupted certificate", "server.crt", wrap("CERTIFICATE", []byte("canary"))},
		{"certificate concatenated DER", "server.crt", wrap("CERTIFICATE", bytes.Join([][]byte{f.server.cert.Raw, f.server.cert.Raw}, nil))},
		{"server certificate bundle", "server.crt", bytes.Join([][]byte{crt, certPEM(f.serverCA.cert)}, nil)},
		{"multiple CA blocks", "client-ca.crt", bytes.Join([][]byte{ca, certPEM(f.serverCA.cert)}, nil)},
		{"multiple key blocks", "server.key", bytes.Join([][]byte{key, key}, nil)},
		{"invalid key DER", "server.key", wrap("PRIVATE KEY", []byte("canary"))},
		{"trailing key DER", "server.key", wrap("PRIVATE KEY", append(bytes.Clone(keyBlock.Bytes), 0))},
		{"wrong key PEM type", "server.key", wrap("EC PRIVATE KEY", keyBlock.Bytes)},
		{"encrypted key PEM type", "server.key", wrap("ENCRYPTED PRIVATE KEY", keyBlock.Bytes)},
		{"key with PEM headers", "server.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Headers: map[string]string{"Proc-Type": "4,ENCRYPTED"}, Bytes: keyBlock.Bytes})},
		{"key does not match leaf", "server.key", keyPEM(t, f.client.key)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := f.write(t)
			write(t, dir, tc.file, tc.data)
			reject(t, dir, "invalid lab TLS material")
		})
	}
}

func TestLoadAcceptsCRLFPEM(t *testing.T) {
	f := newFixture(t)
	dir := f.write(t)
	for name, data := range map[string][]byte{"server.crt": certPEM(f.server.cert), "server.key": keyPEM(t, f.server.key), "client-ca.crt": certPEM(f.clientCA.cert)} {
		write(t, dir, name, bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n")))
	}
	if _, err := labconfig.Load(dir); err != nil {
		t.Fatalf("CRLF PEM refused: %v", err)
	}
}

func TestLoadRejectsInvalidServerLeaf(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name   string
		change func(*x509.Certificate)
		issuer *credential
	}{
		{"expired", expire, &f.serverCA},
		{"future validity", future, &f.serverCA},
		{"IP in CN but missing SAN", func(c *x509.Certificate) { c.IPAddresses = nil; c.Subject.CommonName = "127.0.0.1" }, &f.serverCA},
		{"DNS SAN instead of IP SAN", func(c *x509.Certificate) { c.IPAddresses, c.DNSNames = nil, []string{"127.0.0.1"} }, &f.serverCA},
		{"wrong IP SAN", func(c *x509.Certificate) { c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 2)} }, &f.serverCA},
		{"wrong EKU", func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }, &f.serverCA},
		{"no explicit EKU", func(c *x509.Certificate) { c.ExtKeyUsage = nil }, &f.serverCA},
		{"any EKU instead of explicit server auth", func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} }, &f.serverCA},
		{"leaf key use cannot sign", func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment }, &f.serverCA},
		{"leaf key use can sign certificates", func(c *x509.Certificate) { c.KeyUsage |= x509.KeyUsageCertSign }, &f.serverCA},
		{"CA also marked server auth", func(c *x509.Certificate) { c.IsCA = true; c.KeyUsage |= x509.KeyUsageCertSign }, &f.serverCA},
		{"unsupported critical extension", criticalExtension, &f.serverCA},
		{"self-signed leaf", func(*x509.Certificate) {}, nil},
		{"leaf issued by client CA", func(*x509.Certificate) {}, &f.clientCA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := serverTemplate()
			tc.change(tmpl)
			invalid := f
			invalid.server = issue(t, tmpl, tc.issuer)
			reject(t, invalid.write(t), "invalid lab TLS material")
		})
	}
}

func TestLoadRejectsInvalidClientCA(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name   string
		change func(*x509.Certificate)
		issuer *credential
	}{
		{"expired", expire, nil},
		{"future validity", future, nil},
		{"not a CA", func(c *x509.Certificate) { c.IsCA, c.KeyUsage = false, x509.KeyUsageDigitalSignature }, nil},
		{"missing keyCertSign", func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageDigitalSignature }, nil},
		{"wrong EKU", func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} }, nil},
		{"unsupported critical extension", criticalExtension, nil},
		{"subordinate CA", func(*x509.Certificate) {}, &f.serverCA},
		{"self-issued but signed by another key", func(c *x509.Certificate) { c.Subject = f.serverCA.cert.Subject }, &f.serverCA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := caTemplate(9)
			tc.change(tmpl)
			invalid := f
			invalid.clientCA = issue(t, tmpl, tc.issuer)
			reject(t, invalid.write(t), "invalid lab TLS material")
		})
	}
}

func TestLoadRejectsReusedCAKey(t *testing.T) {
	f := newFixture(t)
	tmpl := caTemplate(9)
	der, err := x509.CreateCertificate(nil, tmpl, tmpl, f.server.key.Public().(ed25519.PublicKey), f.server.key)
	must(t, err)
	f.clientCA.cert, err = x509.ParseCertificate(der)
	must(t, err)
	reject(t, f.write(t), "invalid lab TLS material")
}

func expire(c *x509.Certificate) {
	c.NotAfter = time.Now().Add(-time.Minute)
}

func future(c *x509.Certificate) {
	c.NotBefore = time.Now().Add(time.Minute)
}

func criticalExtension(c *x509.Certificate) {
	c.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 2, 3, 4}, Critical: true, Value: []byte{5, 0}}}
}
