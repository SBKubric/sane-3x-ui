//go:build linux && !android

package main

import (
	"bytes"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	maxInputBytes = 64 << 10
	// Linux O_PATH (not exposed by syscall). Directory traversal needs only
	// search permission on parents, and never opens anything for data reads.
	linuxOPath = 0x200000
)

func loadClientTLS(dir string) *tls.Config {
	uid := uint32(os.Getuid())
	dirFD := openPrivateDir(dir, uid)
	if dirFD < 0 {
		return nil
	}
	defer syscall.Close(dirFD)

	leaf := parseCertificate(readPrivateFile(dirFD, "client.crt", uid, false))
	keyDER := singlePEM(readPrivateFile(dirFD, "client.key", uid, true), "PRIVATE KEY")
	ca := parseCertificate(readPrivateFile(dirFD, "server-ca.crt", uid, false))
	now := time.Now()
	if !validAt(leaf, now) || leaf.IsCA || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) ||
		(leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0) ||
		!validAt(ca, now) || !bytes.Equal(ca.RawSubject, ca.RawIssuer) || !ca.BasicConstraintsValid || !ca.IsCA || ca.CheckSignatureFrom(ca) != nil {
		return nil
	}

	if !validPKCS8Envelope(keyDER) {
		return nil
	}
	key, err := x509.ParsePKCS8PrivateKey(keyDER)
	if err != nil {
		return nil
	}
	signer, signed := key.(crypto.Signer)
	publicKey, comparable := leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !signed || !comparable || !publicKey.Equal(signer.Public()) {
		return nil
	}

	roots := x509.NewCertPool()
	roots.AddCert(ca)
	// Verify the configured root is permitted for server auth. The real server
	// leaf and its loopback IP SAN are verified by neutral.Report at handshake.
	if _, err := ca.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return nil
	}
	return &tls.Config{
		RootCAs: roots,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leaf.Raw}, PrivateKey: signer, Leaf: leaf,
		}},
	}
}

func validPKCS8Envelope(der []byte) bool {
	// This lab uses the three-field PrivateKeyInfo emitted by
	// x509.MarshalPKCS8PrivateKey, with no optional fields.
	var info struct {
		Version   int
		Algorithm pkix.AlgorithmIdentifier
		Key       []byte
	}
	if rest, err := asn1.Unmarshal(der, &info); err != nil || len(rest) != 0 || info.Version != 0 {
		return false
	}
	// Unmarshal ignores extra fields inside a sequence decoded into a struct.
	// Require the original envelope to match the one with only known fields.
	expected, err := asn1.Marshal(info)
	return err == nil && bytes.Equal(der, expected)
}

func validAt(cert *x509.Certificate, now time.Time) bool {
	return cert != nil && !now.Before(cert.NotBefore) && !now.After(cert.NotAfter) && len(cert.UnhandledCriticalExtensions) == 0
}

func parseCertificate(data []byte) *x509.Certificate {
	cert, err := x509.ParseCertificate(singlePEM(data, "CERTIFICATE"))
	if err != nil {
		return nil
	}
	return cert
}

func singlePEM(data []byte, kind string) []byte {
	data = bytes.TrimSpace(data)
	// pem.Decode searches for a later valid block after a malformed one. Do
	// not let it ignore leading junk, another header, or a duplicate block.
	if !bytes.HasPrefix(data, []byte("-----BEGIN "+kind+"-----\n")) &&
		!bytes.HasPrefix(data, []byte("-----BEGIN "+kind+"-----\r\n")) {
		return nil
	}
	if bytes.Count(data, []byte("-----BEGIN ")) != 1 {
		return nil
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != kind || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil
	}
	return block.Bytes
}

// The caller passes a clean absolute path. Pin every directory before advancing
// to the next component, so replacing a name cannot redirect subsequent opens.
func openPrivateDir(dir string, uid uint32) int {
	if dir == "/" {
		return -1
	}
	const flags = linuxOPath | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	fd, err := syscall.Open("/", flags, 0)
	if err != nil {
		return -1
	}
	for component := range strings.SplitSeq(dir[1:], "/") {
		next, err := syscall.Openat(fd, component, flags, 0)
		_ = syscall.Close(fd)
		if err != nil {
			return -1
		}
		fd = next
	}
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil || st.Uid != uid || st.Mode&07777 != 0700 {
		_ = syscall.Close(fd)
		return -1
	}
	return fd
}

func readPrivateFile(dirFD int, name string, uid uint32, key bool) []byte {
	// Open relative to the vetted directory. O_NONBLOCK prevents a swapped-in
	// FIFO from blocking before fstat; no data is read from any nonregular file.
	const flags = syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC | syscall.O_NOCTTY
	fd, err := syscall.Openat(dirFD, name, flags, 0)
	if err != nil {
		return nil
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Uid != uid ||
		!validPrivateFileMode(uint32(st.Mode), key) || st.Size > maxInputBytes {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(file, maxInputBytes+1))
	if err != nil || len(data) > maxInputBytes {
		return nil
	}
	return data
}

func validPrivateFileMode(mode uint32, key bool) bool {
	return mode&0400 != 0 && mode&07077 == 0 && (!key || mode&07777 == 0600)
}
