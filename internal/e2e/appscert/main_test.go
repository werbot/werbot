package main

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The pair loads as a TLS key pair, covers the wildcard of the apps domain
// and is fresh on every run.
func TestPair(t *testing.T) {
	now := time.Now()
	certPEM, keyPEM, err := pair(now)
	require.NoError(t, err)
	kp, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(kp.Certificate[0])
	require.NoError(t, err)
	require.Equal(t, []string{"*." + Domain}, leaf.DNSNames)
	require.True(t, leaf.NotAfter.After(now.Add(23*time.Hour)))

	other, _, err := pair(now)
	require.NoError(t, err)
	require.NotEqual(t, certPEM, other)
}
