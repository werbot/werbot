// Package p3stand holds the phase-3 stand helpers that the red-team,
// cluster and load suites share (test/cluster/phase3.go drives them): the
// test CA, the targets and their resources, the OAuth flow of a remote MCP
// client and the in-process MCP upstream.
package p3stand

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// FakeHost is the name the stand's containers reach the in-process fakes of
// the test (MCP upstream, webhook receiver) at.
const FakeHost = "host.docker.internal"

// CertNames are the names the stand's certificates are issued for: the
// in-process fakes, the client metadata document server (cimd) and the TLS
// front of the API (apitls).
var CertNames = []string{FakeHost, "cimd.werbot.test", "apitls"}

// certTTL is the life of every stand certificate.
const certTTL = 24 * time.Hour

// WriteCerts writes a fresh ed25519 CA to dir/ca.pem and, per name, a
// server certificate for that DNS name to dir/<name>.pem with its key in
// dir/<name>-key.pem. Certificates are 0644 (containers that run as another
// user read them), keys 0600; the CA key is not kept.
func WriteCerts(dir string, names ...string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // the certificates are read by containers of other users
		return err
	}
	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	tmpl, err := template(now, pkix.Name{CommonName: "werbot p3stand CA"})
	if err != nil {
		return err
	}
	tmpl.IsCA, tmpl.BasicConstraintsValid, tmpl.KeyUsage = true, true, x509.KeyUsageCertSign
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, caKey.Public(), caKey)
	if err != nil {
		return err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	if err := writePEM(filepath.Join(dir, "ca.pem"), "CERTIFICATE", der, 0o644); err != nil {
		return err
	}
	for _, name := range names {
		if err := issue(dir, name, ca, caKey, now); err != nil {
			return err
		}
	}
	return nil
}

// issue writes the certificate and key of name, signed by ca.
func issue(dir, name string, ca *x509.Certificate, caKey ed25519.PrivateKey, now time.Time) error {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	tmpl, err := template(now, pkix.Name{CommonName: name})
	if err != nil {
		return err
	}
	tmpl.DNSNames, tmpl.KeyUsage, tmpl.ExtKeyUsage = []string{name}, x509.KeyUsageDigitalSignature, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, pub, caKey)
	if err != nil {
		return err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := writePEM(filepath.Join(dir, name+".pem"), "CERTIFICATE", der, 0o644); err != nil {
		return err
	}
	return writePEM(filepath.Join(dir, name+"-key.pem"), "PRIVATE KEY", pkcs8, 0o600)
}

// template is a certificate valid from a minute before now for certTTL with a random serial.
func template(now time.Time, subject pkix.Name) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	return &x509.Certificate{SerialNumber: serial, Subject: subject, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(certTTL - time.Minute)}, nil
}

func writePEM(path, typ string, der []byte, perm os.FileMode) error {
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), perm); err != nil {
		return err
	}
	return os.Chmod(path, perm) // a file left by an earlier run keeps its mode on WriteFile
}

// CAPEM is the PEM of the CA WriteCerts wrote to dir.
func CAPEM(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "ca.pem")) //nolint:gosec // the harness's own certificate directory
	return string(b), err
}

// ServerTLS is the TLS configuration of a listener that serves the
// certificate of name from dir.
func ServerTLS(dir, name string) (*tls.Config, error) {
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, name+".pem"), filepath.Join(dir, name+"-key.pem"))
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, nil
}
