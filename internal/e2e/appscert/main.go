// Command appscert prints a fresh self-signed certificate and key for
// *.apps.e2e.test as JSON {"cert": "<pem>", "key": "<pem>"}: the Playwright
// apps spec uploads it as the wildcard certificate of a pool. Nothing is
// stored; every run makes a new pair, so no private key lives in the
// repository. It is not part of the werbot binary.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"time"
)

// Domain is the apps domain the certificate covers.
const Domain = "apps.e2e.test"

// pair is a certificate for *.Domain valid for a day, and its key, both PEM.
func pair(now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return nil, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "*." + Domain},
		DNSNames:     []string{"*." + Domain},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

func main() {
	certPEM, keyPEM, err := pair(time.Now())
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(map[string]string{"cert": string(certPEM), "key": string(keyPEM)})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "appscert:", err)
		os.Exit(1)
	}
}
