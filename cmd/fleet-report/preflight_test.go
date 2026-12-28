//go:build linux && !android

package main

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestExecutableRejectsUnsafeInputsBeforeDial(t *testing.T) {
	bin := buildReport(t)
	pki := newReportPKI(t)
	var attempts atomic.Int32
	origin := startReportServer(t, pki, &attempts, http.NotFoundHandler())
	for _, tc := range []struct {
		name string
		edit func(*testing.T, string) string
	}{
		{"directory-mode", func(t *testing.T, dir string) string {
			if os.Chmod(dir, 0750) != nil {
				t.Fatal("could not change directory mode")
			}
			return dir
		}},
		{"directory-symlink", func(t *testing.T, dir string) string {
			link := filepath.Join(t.TempDir(), "fixture-directory-link")
			if os.Symlink(dir, link) != nil {
				t.Fatal("could not create fixture directory link")
			}
			return link
		}},
		{"ancestor-symlink", func(t *testing.T, dir string) string {
			link := filepath.Join(t.TempDir(), "fixture-ancestor-link")
			if os.Symlink(filepath.Dir(dir), link) != nil {
				t.Fatal("could not create fixture ancestor link")
			}
			return filepath.Join(link, filepath.Base(dir))
		}},
		{"missing-file", func(t *testing.T, dir string) string {
			deleteFixture(t, dir, "server-ca.crt")
			return dir
		}},
		{"certificate-mode", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "client.crt", pki.client.pem, 0640)
			return dir
		}},
		{"key-mode", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "client.key", pki.client.keyPEM, 0400)
			return dir
		}},
		{"client-certificate-without-owner-read", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "client.crt", pki.client.pem, 0200)
			return dir
		}},
		{"server-ca-without-owner-read", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "server-ca.crt", pki.serverCA.pem, 0200)
			return dir
		}},
		{"key-without-owner-read", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "client.key", pki.client.keyPEM, 0200)
			return dir
		}},
		{"file-symlink", func(t *testing.T, dir string) string {
			other := pki.writeClientFiles(t)
			deleteFixture(t, dir, "client.key")
			if os.Symlink(filepath.Join(other, "client.key"), filepath.Join(dir, "client.key")) != nil {
				t.Fatal("could not create fixture key link")
			}
			return dir
		}},
		{"fifo", func(t *testing.T, dir string) string {
			deleteFixture(t, dir, "client.key")
			if syscall.Mkfifo(filepath.Join(dir, "client.key"), 0600) != nil {
				t.Fatal("could not create fixture FIFO")
			}
			return dir
		}},
		{"oversized", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "server-ca.crt", padInput(pki.serverCA.pem, (64<<10)+1), 0600)
			return dir
		}},
		{"duplicate-pem", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "server-ca.crt", bytes.Repeat(pki.serverCA.pem, 2), 0600)
			return dir
		}},
		{"malformed-leading-pem", func(t *testing.T, dir string) string {
			bad := []byte("-----BEGIN CERTIFICATE-----\nnot-valid\n-----END CERTIFICATE-----\n")
			writeFixture(t, dir, "client.crt", append(bad, pki.client.pem...), 0600)
			return dir
		}},
		{"trailing-data", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "client.key", append(bytes.Clone(pki.client.keyPEM), []byte("fixture-private-marker")...), 0600)
			return dir
		}},
		{"not-pkcs8", func(t *testing.T, dir string) string {
			sec1, err := x509.MarshalECPrivateKey(pki.client.key)
			if err != nil {
				t.Fatal("could not encode fixture key")
			}
			writeFixture(t, dir, "client.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: sec1}), 0600)
			return dir
		}},
		{"trailing-key-der", func(t *testing.T, dir string) string {
			block, _ := pem.Decode(pki.client.keyPEM)
			block.Bytes = append(block.Bytes, 0x05, 0x00)
			writeFixture(t, dir, "client.key", pem.EncodeToMemory(block), 0600)
			return dir
		}},
		{"pkcs8-version-99", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "client.key", malformedKeyEnvelope(t, pki.client.keyPEM, 99, asn1.RawValue{}), 0600)
			return dir
		}},
		{"pkcs8-in-sequence-extra-field", func(t *testing.T, dir string) string {
			// An empty context-specific [0] attributes field is outside the lab profile.
			extra := asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true}
			writeFixture(t, dir, "client.key", malformedKeyEnvelope(t, pki.client.keyPEM, 0, extra), 0600)
			return dir
		}},
		{"pkcs8-in-sequence-public-key", func(t *testing.T, dir string) string {
			extra := asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 1, Bytes: []byte{0, 0x80}}
			writeFixture(t, dir, "client.key", malformedKeyEnvelope(t, pki.client.keyPEM, 0, extra), 0600)
			return dir
		}},
		{"mismatched-key", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "client.key", pki.server.keyPEM, 0600)
			return dir
		}},
		{"wrong-client-eku", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "client.crt", pki.server.pem, 0600)
			writeFixture(t, dir, "client.key", pki.server.keyPEM, 0600)
			return dir
		}},
		{"expired-client", func(t *testing.T, dir string) string {
			leaf := makeReportCert(t, &pki.clientCA, func(c *x509.Certificate) {
				c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
				c.NotAfter = time.Now().Add(-30 * time.Minute)
			})
			writeFixture(t, dir, "client.crt", leaf.pem, 0600)
			writeFixture(t, dir, "client.key", leaf.keyPEM, 0600)
			return dir
		}},
		{"future-root", func(t *testing.T, dir string) string {
			root := makeReportCert(t, nil, func(c *x509.Certificate) { c.NotBefore = time.Now().Add(30 * time.Minute) })
			writeFixture(t, dir, "server-ca.crt", root.pem, 0600)
			return dir
		}},
		{"not-root", func(t *testing.T, dir string) string {
			writeFixture(t, dir, "server-ca.crt", pki.server.pem, 0600)
			return dir
		}},
		{"not-self-signed-root", func(t *testing.T, dir string) string {
			intermediate := makeReportCert(t, &pki.serverCA, func(c *x509.Certificate) {
				c.Subject = pki.serverCA.cert.Subject // self-issued but signed by a different key
				c.BasicConstraintsValid, c.IsCA, c.KeyUsage = true, true, x509.KeyUsageCertSign
			})
			writeFixture(t, dir, "server-ca.crt", intermediate.pem, 0600)
			return dir
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.edit(t, pki.writeClientFiles(t))
			before := attempts.Load()
			assertReportProcess(t, bin, nil, reportArgs(dir, origin), 1, "", "fleet-report: report failed\n")
			if attempts.Load() != before {
				t.Fatal("unsafe input reached the listener")
			}
		})
	}
}

func malformedKeyEnvelope(t *testing.T, keyPEM []byte, version int, extra asn1.RawValue) []byte {
	t.Helper()
	block, _ := pem.Decode(keyPEM)
	var key struct {
		Version   int
		Algorithm pkix.AlgorithmIdentifier
		Key       []byte
		Extra     asn1.RawValue `asn1:"optional"`
	}
	if rest, err := asn1.Unmarshal(block.Bytes, &key); err != nil || len(rest) != 0 || key.Version != 0 {
		t.Fatal("unexpected fixture key envelope")
	}
	key.Version, key.Extra = version, extra
	der, err := asn1.Marshal(key)
	if err != nil {
		t.Fatal("could not encode fixture key envelope")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestLoadClientTLSAcceptsStandardPKCS8Signers(t *testing.T) {
	pki := newReportPKI(t)
	for _, tc := range []struct {
		name     string
		generate func() (crypto.Signer, error)
	}{
		{"ECDSA", func() (crypto.Signer, error) { return pki.client.key, nil }},
		{"RSA", func() (crypto.Signer, error) { return rsa.GenerateKey(rand.Reader, 2048) }},
		{"Ed25519", func() (crypto.Signer, error) {
			_, key, err := ed25519.GenerateKey(rand.Reader)
			return key, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := tc.generate()
			if err != nil {
				t.Fatal("could not generate fixture signer")
			}
			certDER, err := x509.CreateCertificate(rand.Reader, pki.client.cert, pki.clientCA.cert, key.Public(), pki.clientCA.key)
			if err != nil {
				t.Fatal("could not create fixture certificate")
			}
			keyDER, err := x509.MarshalPKCS8PrivateKey(key)
			if err != nil {
				t.Fatal("could not encode fixture signer")
			}
			dir := pki.writeClientFiles(t)
			writeFixture(t, dir, "client.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0400)
			writeFixture(t, dir, "client.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600)
			if loadClientTLS(dir) == nil {
				t.Fatal("standard PKCS8 signer was rejected")
			}
		})
	}
}

func TestPrivateFileModeRequiresOwnerRead(t *testing.T) {
	// This is an explicit input policy, independent of the process's ability
	// to open a mode-0200 file (e.g. with Linux DAC override).
	for _, mode := range []uint32{0000, 0100, 0200, 0300} {
		if validPrivateFileMode(mode, false) || validPrivateFileMode(mode, true) {
			t.Errorf("mode %04o without owner-read was accepted", mode)
		}
	}
	if !validPrivateFileMode(0400, false) || !validPrivateFileMode(0600, false) || !validPrivateFileMode(0600, true) {
		t.Fatal("valid owner-readable private modes were rejected")
	}
}

func TestLoadClientTLSInputLimitIsInclusive(t *testing.T) {
	pki := newReportPKI(t)
	dir := pki.writeClientFiles(t)
	writeFixture(t, dir, "client.crt", padInput(pki.client.pem, 64<<10), 0400)
	writeFixture(t, dir, "client.key", padInput(pki.client.keyPEM, 64<<10), 0600)
	writeFixture(t, dir, "server-ca.crt", padInput(pki.serverCA.pem, 64<<10), 0400)
	if loadClientTLS(dir) == nil {
		t.Fatal("input exactly at the byte limit was rejected")
	}
}

func TestPrivateInputsRejectWrongOwner(t *testing.T) {
	dir := newReportPKI(t).writeClientFiles(t)
	uid := uint32(os.Getuid())
	if fd := openPrivateDir(dir, uid^1); fd >= 0 {
		_ = syscall.Close(fd)
		t.Fatal("wrong-owner directory was accepted")
	}
	fd := openPrivateDir(dir, uid)
	if fd < 0 {
		t.Fatal("owner's directory was rejected")
	}
	defer syscall.Close(fd)
	if readPrivateFile(fd, "client.crt", uid^1, false) != nil {
		t.Fatal("wrong-owner file was accepted")
	}
}

func padInput(data []byte, limit int) []byte {
	return append(bytes.Clone(data), bytes.Repeat([]byte(" "), limit-len(data))...)
}

func deleteFixture(t *testing.T, dir, name string) {
	t.Helper()
	if os.Remove(filepath.Join(dir, name)) != nil {
		t.Fatal("could not remove fixture file")
	}
}
