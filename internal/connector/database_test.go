package connector

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidDatabaseGlobs(t *testing.T) {
	assert.True(t, ValidDatabaseGlobs(nil, 63))
	assert.True(t, ValidDatabaseGlobs([]string{"app_*", "reports"}, 63))
	assert.True(t, ValidDatabaseGlobs(make64(), 63))
	assert.False(t, ValidDatabaseGlobs(append(make64(), "x"), 63), "65 globs")
	assert.False(t, ValidDatabaseGlobs([]string{"["}, 63), "bad pattern")
	assert.False(t, ValidDatabaseGlobs([]string{""}, 63), "empty")
	assert.True(t, ValidDatabaseGlobs([]string{strings.Repeat("g", 63)}, 63))
	assert.False(t, ValidDatabaseGlobs([]string{strings.Repeat("g", 64)}, 63), "over maxName")
}

func make64() []string {
	g := make([]string, 64)
	for i := range g {
		g[i] = "d"
	}
	return g
}

func TestValidCAPEM(t *testing.T) {
	ca := testCAPEM(t)
	assert.True(t, ValidCAPEM("", false))
	assert.False(t, ValidCAPEM("", true), "required")
	assert.True(t, ValidCAPEM(ca, true))
	assert.True(t, ValidCAPEM(ca, false))
	assert.False(t, ValidCAPEM("junk", false))
	assert.False(t, ValidCAPEM(ca+strings.Repeat("\n", 65536), false), "over 65536 bytes")
}

func testCAPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, NotBefore: time.Now(),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
