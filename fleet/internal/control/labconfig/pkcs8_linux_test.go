//go:build linux && !android

package labconfig_test

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/labconfig"
)

func TestLoadRejectsMalformedPKCS8Envelope(t *testing.T) {
	f := newFixture(t)
	dir := f.write(t)
	der := writeStandardKey(t, dir, f, p256Key(t))
	if _, err := labconfig.Load(dir); err != nil {
		t.Fatalf("unmodified PKCS#8 fixture refused: %v", err)
	}
	type privateKeyInfo struct {
		Version    int
		Algorithm  asn1.RawValue
		PrivateKey []byte
	}
	var original privateKeyInfo
	if rest, err := asn1.Unmarshal(der, &original); err != nil || len(rest) != 0 || original.Version != 0 {
		t.Fatal("synthetic fixture is not PKCS#8 version 0")
	}
	marshal := func(t *testing.T, info privateKeyInfo) []byte {
		t.Helper()
		der, err := asn1.Marshal(info)
		must(t, err)
		return der
	}
	for _, tc := range []struct {
		name string
		edit func(*testing.T) []byte
	}{
		{"version 99", func(t *testing.T) []byte {
			info := original
			info.Version = 99
			return marshal(t, info)
		}},
		{"version 1", func(t *testing.T) []byte {
			info := original
			info.Version = 1
			return marshal(t, info)
		}},
		{"attributes", func(t *testing.T) []byte {
			return appendDERField(t, der, asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true})
		}},
		{"public key", func(t *testing.T) []byte {
			return appendDERField(t, der, asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 1, Bytes: []byte{0, 0x42}})
		}},
		{"extra in sequence", func(t *testing.T) []byte {
			return appendDERField(t, der, asn1.RawValue{Tag: asn1.TagNull})
		}},
		{"extra in AlgorithmIdentifier", func(t *testing.T) []byte {
			// The generated ECDSA identifier already has its curve parameter.
			info := original
			info.Algorithm = asn1.RawValue{FullBytes: appendDERField(t, info.Algorithm.FullBytes, asn1.RawValue{Tag: asn1.TagNull})}
			return marshal(t, info)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, dir, "server.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: tc.edit(t)}))
			reject(t, dir, "invalid lab TLS material")
		})
	}
}

func appendDERField(t *testing.T, der []byte, field asn1.RawValue) []byte {
	t.Helper()
	var seq asn1.RawValue
	rest, err := asn1.Unmarshal(der, &seq)
	if err != nil || len(rest) != 0 || seq.Tag != asn1.TagSequence || !seq.IsCompound {
		t.Fatal("synthetic fixture is not one DER sequence")
	}
	extra, err := asn1.Marshal(field)
	must(t, err)
	seq.FullBytes = nil
	seq.Bytes = append(bytes.Clone(seq.Bytes), extra...)
	out, err := asn1.Marshal(seq)
	must(t, err)
	return out
}

func TestLoadAcceptsStandardPKCS8KeyTypes(t *testing.T) {
	f := newFixture(t)
	dir := f.write(t)
	for _, tc := range []struct {
		name string
		key  func(*testing.T) crypto.Signer
	}{
		{"Ed25519", func(*testing.T) crypto.Signer { return f.server.key }},
		{"ECDSA P-256", p256Key},
		{"RSA", func(t *testing.T) crypto.Signer {
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			must(t, err)
			return key
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeStandardKey(t, dir, f, tc.key(t))
			if _, err := labconfig.Load(dir); err != nil {
				t.Fatalf("standard PKCS#8 refused: %v", err)
			}
		})
	}
}

func p256Key(t *testing.T) crypto.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	return key
}

func writeStandardKey(t *testing.T, dir string, f fixture, key crypto.Signer) []byte {
	t.Helper()
	leaf, err := x509.CreateCertificate(rand.Reader, serverTemplate(), f.serverCA.cert, key.Public(), f.serverCA.key)
	must(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	must(t, err)
	write(t, dir, "server.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf}))
	write(t, dir, "server.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return der
}
