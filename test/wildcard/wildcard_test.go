package wildcard

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The pair loads as a TLS key pair, covers the wildcard of the domain only,
// verifies as its own root for a host under it and is fresh on every call.
func TestPair(t *testing.T) {
	now := time.Now()
	certPEM, keyPEM, err := Pair("apps.example.test", now)
	require.NoError(t, err)
	kp, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(kp.Certificate[0])
	require.NoError(t, err)
	require.Equal(t, []string{"*.apps.example.test"}, leaf.DNSNames)
	require.True(t, leaf.NotAfter.After(now.Add(23*time.Hour)))
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "grafana.apps.example.test", CurrentTime: now})
	require.NoError(t, err)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "grafana.other.example.test", CurrentTime: now})
	require.Error(t, err, "a host outside the domain")

	other, _, err := Pair("apps.example.test", now)
	require.NoError(t, err)
	require.NotEqual(t, certPEM, other)
}
