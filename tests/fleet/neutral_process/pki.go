//go:build fleet_neutral_process

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"time"
)

const (
	nodeID        = "018e8000-0000-7000-8000-000000000001"
	foreignNodeID = "018e8000-0000-7000-8000-000000000002"
	incarnation   = "018e8000-0000-7000-8000-000000000003"
	generation    = "7"
	loopback      = "127.0.0.1"
)

var errPKI = errors.New("could not generate synthetic trust fixture")

type fixture struct {
	serverDir, reportDir, untrustedDir string
	fingerprint                        string
	trustedTLS, untrustedTLS           *tls.Config
}

type material struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func issue(t x509.Certificate, signer *material) (material, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return material{}, errPKI
	}
	if signer == nil {
		signer = &material{cert: &t, key: key}
	}
	der, err := x509.CreateCertificate(rand.Reader, &t, signer.cert, &key.PublicKey, signer.key)
	if err != nil {
		return material{}, errPKI
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return material{}, errPKI
	}
	return material{cert: cert, key: key}, nil
}

func generateFixture(dir string) (fixture, error) {
	now := time.Now()
	base := x509.Certificate{NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true}
	ca := func(name string) (material, error) {
		t := base
		t.Subject = pkix.Name{CommonName: name}
		t.IsCA, t.KeyUsage, t.MaxPathLenZero = true, x509.KeyUsageCertSign, true
		return issue(t, nil)
	}
	serverCA, err := ca("synthetic server CA")
	if err != nil {
		return fixture{}, err
	}
	clientCA, err := ca("synthetic client CA")
	if err != nil {
		return fixture{}, err
	}
	// Use a different key but the same CA name so ordinary TLS client selection
	// presents this leaf instead of silently turning the probe into no-cert.
	otherCA, err := ca("synthetic client CA")
	if err != nil {
		return fixture{}, err
	}
	leaf := base
	leaf.KeyUsage = x509.KeyUsageDigitalSignature
	leaf.Subject = pkix.Name{CommonName: "synthetic server"}
	leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	leaf.IPAddresses = []net.IP{net.ParseIP(loopback)}
	server, err := issue(leaf, &serverCA)
	if err != nil {
		return fixture{}, err
	}
	leaf.Subject = pkix.Name{CommonName: "synthetic reporter"}
	leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	leaf.IPAddresses = nil
	client, err := issue(leaf, &clientCA)
	if err != nil {
		return fixture{}, err
	}
	otherClient, err := issue(leaf, &otherCA)
	if err != nil {
		return fixture{}, err
	}

	hash := sha256.Sum256(client.cert.Raw)
	f := fixture{
		serverDir: filepath.Join(dir, "server"), reportDir: filepath.Join(dir, "report"),
		untrustedDir: filepath.Join(dir, "untrusted"), fingerprint: hex.EncodeToString(hash[:]),
	}
	bindings, err := json.Marshal([]struct {
		NodeID      string `json:"nodeId"`
		Fingerprint string `json:"fingerprint"`
		Incarnation string `json:"incarnation"`
		Generation  string `json:"generation"`
	}{{nodeID, f.fingerprint, incarnation, generation}})
	if err != nil {
		return fixture{}, errPKI
	}
	if _, err := writeIdentity(f.serverDir, "server", server); err != nil {
		return fixture{}, err
	}
	if writePrivate(f.serverDir, "client-ca.crt", certPEM(clientCA.cert)) != nil ||
		writePrivate(f.serverDir, "bindings.json", bindings) != nil {
		return fixture{}, errPKI
	}
	roots := x509.NewCertPool()
	roots.AddCert(serverCA.cert)
	for _, v := range []struct {
		dir    string
		client material
		config **tls.Config
	}{{f.reportDir, client, &f.trustedTLS}, {f.untrustedDir, otherClient, &f.untrustedTLS}} {
		pair, err := writeIdentity(v.dir, "client", v.client)
		if err != nil || writePrivate(v.dir, "server-ca.crt", certPEM(serverCA.cert)) != nil {
			return fixture{}, errPKI
		}
		*v.config = &tls.Config{RootCAs: roots, ServerName: loopback, Certificates: []tls.Certificate{pair},
			MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13}
	}
	return f, nil
}

func certPEM(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

func writeIdentity(dir, name string, identity material) (tls.Certificate, error) {
	der, err := x509.MarshalPKCS8PrivateKey(identity.key)
	if err != nil || os.Mkdir(dir, 0700) != nil {
		return tls.Certificate{}, errPKI
	}
	cert, key := certPEM(identity.cert), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if writePrivate(dir, name+".crt", cert) != nil || writePrivate(dir, name+".key", key) != nil {
		return tls.Certificate{}, errPKI
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return tls.Certificate{}, errPKI
	}
	return pair, nil
}

func writePrivate(dir, name string, data []byte) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errPKI
	}
	_, err = f.Write(data)
	if f.Close() != nil || err != nil {
		return errPKI
	}
	return nil
}
