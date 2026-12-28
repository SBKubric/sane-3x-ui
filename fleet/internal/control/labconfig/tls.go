package labconfig

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"slices"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/neutralserver"
)

func loadTLS(files labFiles, now time.Time) (*tls.Config, bool) {
	leaf, ok := parseCertificate(files.cert)
	if !ok || !validServerLeaf(leaf, now) {
		return nil, false
	}
	ca, ok := parseCertificate(files.clientCA)
	if !ok || !validTime(ca, now) || !ca.BasicConstraintsValid || !ca.IsCA ||
		ca.KeyUsage&x509.KeyUsageCertSign == 0 || !bytes.Equal(ca.RawIssuer, ca.RawSubject) || ca.CheckSignatureFrom(ca) != nil {
		return nil, false
	}
	// The client root must not issue the server identity or share its key.
	if leaf.CheckSignatureFrom(ca) == nil || bytes.Equal(leaf.RawSubjectPublicKeyInfo, ca.RawSubjectPublicKeyInfo) {
		return nil, false
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := ca.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, false
	}

	der, ok := singlePEM(files.key, "PRIVATE KEY")
	if !ok || !validPrivateKeyInfo(der) {
		return nil, false
	}
	key, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, false
	}
	cert := tls.Certificate{Certificate: [][]byte{leaf.Raw}, Leaf: leaf, PrivateKey: key}
	// Reject keys that can't sign TLS 1.3 handshakes, without making a connection.
	hello := tls.ClientHelloInfo{
		SupportedVersions: []uint16{tls.VersionTLS13},
		SignatureSchemes: []tls.SignatureScheme{tls.Ed25519, tls.ECDSAWithP256AndSHA256, tls.ECDSAWithP384AndSHA384,
			tls.ECDSAWithP521AndSHA512, tls.PSSWithSHA256, tls.PSSWithSHA384, tls.PSSWithSHA512},
	}
	if hello.SupportsCertificate(&cert) != nil {
		return nil, false
	}
	// ServerTLS checks that the signer matches the leaf and installs the
	// static mTLS policy. The server CA is only available to the client;
	// verification of the server leaf's chain belongs to the client.
	cfg, err := neutralserver.ServerTLS(cert, roots)
	return cfg, err == nil
}

// ParsePKCS8PrivateKey decodes the key algorithm and its payload but does not
// enforce version 0 or consume every field in the enclosing sequence. Walk
// the lab's three-field PrivateKeyInfo before handing it to that parser.
func validPrivateKeyInfo(der []byte) bool {
	fields, rest, ok := takeDERSequence(der)
	if !ok || len(rest) != 0 {
		return false
	}
	var version int
	fields, err := asn1.Unmarshal(fields, &version)
	if err != nil || version != 0 {
		return false
	}
	algorithm, fields, ok := takeDERSequence(fields)
	if !ok {
		return false
	}
	var oid asn1.ObjectIdentifier
	params, err := asn1.Unmarshal(algorithm, &oid)
	if err != nil {
		return false
	}
	if len(params) != 0 {
		// AlgorithmIdentifier has one optional parameter. Its meaning is
		// owned by x509, but nothing may follow it in the identifier.
		if rest, err := asn1.Unmarshal(params, new(asn1.RawValue)); err != nil || len(rest) != 0 {
			return false
		}
	}
	var key asn1.RawValue
	rest, err = asn1.Unmarshal(fields, &key)
	return err == nil && len(rest) == 0 && key.Class == asn1.ClassUniversal &&
		key.Tag == asn1.TagOctetString && !key.IsCompound && len(key.Bytes) != 0
}

func takeDERSequence(der []byte) (fields, rest []byte, ok bool) {
	var seq asn1.RawValue
	rest, err := asn1.Unmarshal(der, &seq)
	if err != nil || seq.Class != asn1.ClassUniversal || seq.Tag != asn1.TagSequence || !seq.IsCompound {
		return nil, nil, false
	}
	return seq.Bytes, rest, true
}

func validServerLeaf(leaf *x509.Certificate, now time.Time) bool {
	if leaf.IsCA || leaf.KeyUsage&x509.KeyUsageCertSign != 0 || len(leaf.UnhandledCriticalExtensions) != 0 || !validTime(leaf, now) ||
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || leaf.VerifyHostname("127.0.0.1") != nil {
		return false
	}
	for _, ext := range leaf.Extensions {
		if ext.Id.Equal(asn1.ObjectIdentifier{2, 5, 29, 15}) && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
			return false
		}
	}
	switch leaf.SignatureAlgorithm {
	case x509.SHA256WithRSA, x509.SHA384WithRSA, x509.SHA512WithRSA,
		x509.SHA256WithRSAPSS, x509.SHA384WithRSAPSS, x509.SHA512WithRSAPSS,
		x509.ECDSAWithSHA256, x509.ECDSAWithSHA384, x509.ECDSAWithSHA512, x509.PureEd25519:
		return leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) != nil
	default:
		return false
	}
}

func validTime(cert *x509.Certificate, now time.Time) bool {
	return !now.Before(cert.NotBefore) && now.Before(cert.NotAfter)
}

func parseCertificate(data []byte) (*x509.Certificate, bool) {
	der, ok := singlePEM(data, "CERTIFICATE")
	if !ok {
		return nil, false
	}
	cert, err := x509.ParseCertificate(der)
	return cert, err == nil
}

// Unlike pem.Decode, this cannot skip a malformed block, accept headers, or
// silently select one object from a bundle. Permit outer whitespace and CRLF.
func singlePEM(data []byte, kind string) ([]byte, bool) {
	data = bytes.Trim(data, " \t\r\n")
	header, body, found := bytes.Cut(data, []byte("\n"))
	if !found || string(bytes.TrimSuffix(header, []byte("\r"))) != "-----BEGIN "+kind+"-----" {
		return nil, false
	}
	body, found = bytes.CutSuffix(body, []byte("\n-----END "+kind+"-----"))
	if !found {
		return nil, false
	}
	der := make([]byte, base64.StdEncoding.DecodedLen(len(body)))
	n, err := base64.StdEncoding.Strict().Decode(der, body)
	if err != nil || n == 0 {
		return nil, false
	}
	return der[:n], true
}
