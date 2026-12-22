package samlidp_test

import (
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/samlidp"
)

// brokenSigner has the public key of the signer it wraps and never signs.
type brokenSigner struct{ crypto.Signer }

func (brokenSigner) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) {
	return nil, errors.New("no signature")
}

func TestNewKey(t *testing.T) {
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	_, der, err := samlidp.NewKey("Werbot SAML IdP 0195", now)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "Werbot SAML IdP 0195" || cert.Issuer.CommonName != cert.Subject.CommonName {
		t.Errorf("subject %v, issuer %v", cert.Subject, cert.Issuer)
	}
	if !cert.NotBefore.Equal(now.Add(-time.Minute)) || !cert.NotAfter.Equal(now.AddDate(10, 0, 0)) {
		t.Errorf("valid from %v to %v", cert.NotBefore, cert.NotAfter)
	}
}

// TestNewKeyCertificate: the certificate belongs to the key and is what a
// service provider accepts: X.509 v3, RSA-2048 with SHA-256, not a CA.
func TestNewKeyCertificate(t *testing.T) {
	k := testKey(t)
	key, cert := k.Signer.(*rsa.PrivateKey), k.Cert
	if key.N.BitLen() != 2048 || !key.PublicKey.Equal(cert.PublicKey) {
		t.Errorf("a key of %d bits, of the certificate: %v", key.N.BitLen(), key.PublicKey.Equal(cert.PublicKey))
	}
	if err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature); err != nil {
		t.Errorf("not signed by its own key: %v", err)
	}
	if cert.Version != 3 || cert.IsCA || cert.KeyUsage != x509.KeyUsageDigitalSignature || cert.SignatureAlgorithm != x509.SHA256WithRSA {
		t.Errorf("version %d, CA %v, usage %v, algorithm %v", cert.Version, cert.IsCA, cert.KeyUsage, cert.SignatureAlgorithm)
	}
}
