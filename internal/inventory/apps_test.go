package inventory_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const appsDomain = "apps.example.test"

// appsCert is a self-signed certificate for dns names, generated in the test.
func appsCert(t *testing.T, notAfter time.Time, dns ...string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "apps.example.test"},
		DNSNames: dns, NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})
}

func TestParseAppsCert(t *testing.T) {
	now := time.Now()
	notAfter := now.Add(90 * 24 * time.Hour).Truncate(time.Second)
	cert, key := appsCert(t, notAfter, "*."+appsDomain)
	chain, got, err := inventory.ParseAppsCert(appsDomain, cert, key, now)
	require.NoError(t, err, "positive control")
	assert.True(t, notAfter.Equal(got))
	assert.Len(t, chain, 1, "the leaf")

	_, otherKey := appsCert(t, notAfter, "*."+appsDomain)
	expired, expiredKey := appsCert(t, now.Add(-time.Minute), "*."+appsDomain)
	nonWild, nonWildKey := appsCert(t, notAfter, "grafana."+appsDomain)
	for name, c := range map[string]struct {
		domain    string
		cert, key []byte
		want      string
	}{
		"another domain":       {"other.example.test", cert, key, "certificate does not cover *.other.example.test"},
		"not a wildcard":       {appsDomain, nonWild, nonWildKey, "certificate does not cover *." + appsDomain},
		"another key":          {appsDomain, cert, otherKey, "certificate and key do not match"},
		"not a pem":            {appsDomain, []byte("x"), key, "certificate and key do not match"},
		"expired":              {appsDomain, expired, expiredKey, "certificate has expired"},
		"upper case":           {"Apps.Example.test", cert, key, "invalid apps domain"},
		"leading dash":         {"-a.example.test", cert, key, "invalid apps domain"},
		"one label":            {"example", cert, key, "invalid apps domain"},
		"empty":                {"", cert, key, "invalid apps domain"},
		"cert past 64 KiB":     {appsDomain, append(cert[:len(cert):len(cert)], make([]byte, 64<<10)...), key, "certificate is too large"},
		"key past 16 KiB":      {appsDomain, cert, append(key[:len(key):len(key)], make([]byte, 16<<10)...), "key is too large"},
		"domain past 253 byte": {strings.Repeat(strings.Repeat("a", 63)+".", 4) + "test", cert, key, "invalid apps domain"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := inventory.ParseAppsCert(c.domain, c.cert, c.key, now)
			require.ErrorIs(t, err, apperr.ErrInvalidArgument)
			assert.ErrorContains(t, err, c.want)
			assert.NotContains(t, err.Error(), "PRIVATE KEY", "the key is never in an error")
		})
	}
}

// poolCert reads the stored certificate row of a pool.
func poolCert(t *testing.T, e gwEnv, gatewayID uuid.UUID) (certPEM string, ciphertext []byte, keyID string, notAfter time.Time, found bool) {
	t.Helper()
	rows, err := e.sys.Query(context.Background(),
		"SELECT cert_pem, key_ciphertext, key_id, not_after FROM gateway_tls_cert WHERE gateway_id = $1", gatewayID)
	require.NoError(t, err)
	defer rows.Close()
	if !rows.Next() {
		return "", nil, "", time.Time{}, false
	}
	require.NoError(t, rows.Scan(&certPEM, &ciphertext, &keyID, &notAfter))
	return certPEM, ciphertext, keyID, notAfter, true
}

func TestSetAppsDomain(t *testing.T) {
	e := gwSetup(t)
	pool := e.newPool(t, "edge")
	notAfter := time.Now().Add(90 * 24 * time.Hour).Truncate(time.Second)
	cert, key := appsCert(t, notAfter, "*."+appsDomain)
	in := inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: appsDomain, CertPEM: cert, KeyPEM: key}

	got, err := e.gw.SetAppsDomain(e.ctx, in)
	require.NoError(t, err)
	assert.Equal(t, appsDomain, got.AppsDomain)
	require.NotNil(t, got.AppsCertNotAfter)
	assert.True(t, notAfter.Equal(*got.AppsCertNotAfter))
	assert.Equal(t, "edge", got.Name)

	storedCert, ciphertext, keyID, stored, found := poolCert(t, e, pool.ID)
	require.True(t, found)
	assert.Equal(t, string(cert), storedCert)
	assert.NotEqual(t, key, ciphertext, "the key is sealed")
	assert.NotContains(t, string(ciphertext), "PRIVATE KEY")
	assert.True(t, strings.HasPrefix(keyID, "org:"), "the key of the organization: %s", keyID)
	assert.True(t, notAfter.Equal(stored))
	plain, err := e.keys.Open(t.Context(), e.org, ciphertext, keyID)
	require.NoError(t, err)
	assert.Equal(t, key, plain)

	sum := sha256.Sum256(parseCert(t, cert).Raw)
	var data string
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT data::text FROM audit_event WHERE action = 'gateway.apps_domain.set' AND target_id = $1 AND actor_user_id = $2",
		pool.ID.String(), e.owner).Scan(&data))
	assert.Contains(t, data, appsDomain)
	assert.Contains(t, data, hex.EncodeToString(sum[:]))
	assert.NotContains(t, data, "PRIVATE KEY")
	assert.NotContains(t, data, strings.Split(string(key), "\n")[1], "no part of the key in the audit")

	// a second call replaces the row
	cert2, key2 := appsCert(t, notAfter.Add(time.Hour), "*."+appsDomain)
	_, err = e.gw.SetAppsDomain(e.ctx, inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: appsDomain, CertPEM: cert2, KeyPEM: key2})
	require.NoError(t, err)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM gateway_tls_cert WHERE gateway_id = $1", pool.ID))

	// an invalid certificate leaves the stored one
	_, err = e.gw.SetAppsDomain(e.ctx, inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: appsDomain, CertPEM: cert, KeyPEM: key2})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	storedCert, _, _, _, _ = poolCert(t, e, pool.ID)
	assert.Equal(t, string(cert2), storedCert)

	member := dbtest.User(t, e.pool, e.org, "member")
	memberCtx := principal.With(context.Background(), principal.Principal{UserID: member, OrgID: e.org, Role: "member"})
	_, err = e.gw.SetAppsDomain(memberCtx, in)
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)
	admin := dbtest.User(t, e.pool, e.org, "admin")
	adminCtx := principal.With(context.Background(), principal.Principal{UserID: admin, OrgID: e.org, Role: "admin"})
	_, err = e.gw.SetAppsDomain(adminCtx, in)
	assert.NoError(t, err, "an admin may")
}

func TestSetAppsDomainForeignOrg(t *testing.T) {
	e := gwSetup(t)
	pool := e.newPool(t, "edge")
	otherCtx, _ := e.otherOrg(t)
	cert, key := appsCert(t, time.Now().Add(time.Hour), "*."+appsDomain)

	_, err := e.gw.SetAppsDomain(otherCtx, inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: appsDomain, CertPEM: cert, KeyPEM: key})
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	assert.ErrorIs(t, e.gw.DeleteAppsCert(otherCtx, pool.ID), apperr.ErrNotFound)
	_, _, _, _, found := poolCert(t, e, pool.ID)
	assert.False(t, found, "the foreign call stored nothing")
	_, err = e.gw.SetAppsDomain(e.ctx, inventory.SetAppsDomainInput{GatewayID: uuid.New(), Domain: appsDomain, CertPEM: cert, KeyPEM: key})
	assert.ErrorIs(t, err, apperr.ErrNotFound)
}

func TestDeleteAppsCert(t *testing.T) {
	e := gwSetup(t)
	pool := e.newPool(t, "edge")
	cert, key := appsCert(t, time.Now().Add(time.Hour), "*."+appsDomain)
	_, err := e.gw.SetAppsDomain(e.ctx, inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: appsDomain, CertPEM: cert, KeyPEM: key})
	require.NoError(t, err)

	require.NoError(t, e.gw.DeleteAppsCert(e.ctx, pool.ID))
	_, _, _, _, found := poolCert(t, e, pool.ID)
	assert.False(t, found)
	gs, err := e.gw.List(e.ctx)
	require.NoError(t, err)
	require.Len(t, gs, 1)
	assert.Empty(t, gs[0].AppsDomain)
	assert.Nil(t, gs[0].AppsCertNotAfter)
	assert.Equal(t, 1, e.count(t, `SELECT count(*) FROM audit_event WHERE action = 'gateway.apps_domain.set' AND target_id = $1
		AND data->>'domain' = ''`, pool.ID.String()))

	member := dbtest.User(t, e.pool, e.org, "member")
	err = e.gw.DeleteAppsCert(principal.With(context.Background(), principal.Principal{UserID: member, OrgID: e.org, Role: "member"}), pool.ID)
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)
}

func TestAppsTLS(t *testing.T) {
	e := gwSetup(t)
	pool := e.newPool(t, "edge")
	_, err := e.gw.AppsTLS(context.Background(), e.org, pool.ID)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "no certificate yet")
	assert.ErrorContains(t, err, "apps domain is not configured")

	notAfter := time.Now().Add(90 * 24 * time.Hour).Truncate(time.Second)
	cert, key := appsCert(t, notAfter, "*."+appsDomain)
	_, err = e.gw.SetAppsDomain(e.ctx, inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: appsDomain, CertPEM: cert, KeyPEM: key})
	require.NoError(t, err)

	got, err := e.gw.AppsTLS(context.Background(), e.org, pool.ID)
	require.NoError(t, err)
	assert.Equal(t, inventory.AppsTLS{Domain: appsDomain, CertPEM: cert, KeyPEM: key, NotAfter: got.NotAfter}, got)
	assert.True(t, notAfter.Equal(got.NotAfter))

	_, otherOrg := e.otherOrg(t)
	_, err = e.gw.AppsTLS(context.Background(), otherOrg, pool.ID)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a pool of another organization")
	_, err = e.gw.AppsTLS(context.Background(), e.org, uuid.New())
	assert.ErrorIs(t, err, apperr.ErrNotFound)
}

// A private key pasted into the certificate field (a combined PEM) is not
// stored, returned or audited; the fingerprint is the leaf's.
func TestSetAppsDomainStoresOnlyCertificates(t *testing.T) {
	e := gwSetup(t)
	pool := e.newPool(t, "edge")
	cert, key := appsCert(t, time.Now().Add(time.Hour), "*."+appsDomain)
	extra, _ := appsCert(t, time.Now().Add(time.Hour), "ca.example.test") // a second certificate of the chain
	combined := append(append(append([]byte("note\n"), key...), cert...), extra...)
	_, err := e.gw.SetAppsDomain(e.ctx, inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: appsDomain, CertPEM: combined, KeyPEM: key})
	require.NoError(t, err)

	storedCert, _, _, _, _ := poolCert(t, e, pool.ID)
	assert.Equal(t, string(cert)+string(extra), storedCert, "only the certificates, re-encoded, in order")
	got, err := e.gw.AppsTLS(context.Background(), e.org, pool.ID)
	require.NoError(t, err)
	assert.Equal(t, append(cert[:len(cert):len(cert)], extra...), got.CertPEM)
	assert.Equal(t, key, got.KeyPEM, "the sealed key is the key field")
	var data string
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT data::text FROM audit_event WHERE action = 'gateway.apps_domain.set' AND target_id = $1", pool.ID.String()).Scan(&data))
	assert.NotContains(t, data, "PRIVATE KEY")
	sum := sha256.Sum256(parseCert(t, cert).Raw)
	assert.Contains(t, data, hex.EncodeToString(sum[:]), "the leaf's fingerprint")
}

// The role is checked before the certificate: a member with a bad one is
// denied, not told what is wrong with it.
func TestSetAppsDomainRoleBeforeValidation(t *testing.T) {
	e := gwSetup(t)
	pool := e.newPool(t, "edge")
	member := dbtest.User(t, e.pool, e.org, "member")
	_, err := e.gw.SetAppsDomain(principal.With(context.Background(), principal.Principal{UserID: member, OrgID: e.org, Role: "member"}),
		inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: "BAD", CertPEM: []byte("x"), KeyPEM: []byte("y")})
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)
	_, err = e.gw.SetAppsDomain(e.ctx, inventory.SetAppsDomainInput{GatewayID: pool.ID, Domain: "BAD", CertPEM: []byte("x"), KeyPEM: []byte("y")})
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument, "positive control: the owner gets the validation error")
}
