package samlidp

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"time"
)

const (
	keyBits  = 2048
	keyYears = 10
)

// NewKey makes a signing key and its self-signed certificate (DER), valid
// for ten years.
func NewKey(commonName string, now time.Time) (*rsa.PrivateKey, []byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return nil, nil, fmt.Errorf("samlidp: signing key: %w", err)
	}
	tpl := &x509.Certificate{ // CreateCertificate makes the serial number
		Subject:   pkix.Name{CommonName: commonName},
		NotBefore: now.Add(-ClockSkew), NotAfter: now.AddDate(keyYears, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("samlidp: certificate: %w", err)
	}
	return key, der, nil
}
