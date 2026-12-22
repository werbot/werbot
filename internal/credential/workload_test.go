package credential_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

func parseCert(t *testing.T, p []byte) *x509.Certificate {
	t.Helper()
	b, rest := pem.Decode(p)
	require.NotNil(t, b)
	require.Empty(t, bytes.TrimSpace(rest))
	c, err := x509.ParseCertificate(b.Bytes)
	require.NoError(t, err)
	return c
}

// csr is a CSR of key with the subject CN other.
func csr(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "other"}}, key)
	require.NoError(t, err)
	return der
}

// bigCSR is a valid CSR of key over 4096 bytes.
func bigCSR(t *testing.T, key any) []byte {
	t.Helper()
	names := make([]string, 300)
	for i := range names {
		names[i] = fmt.Sprintf("host-%d.example.test", i)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: names}, key)
	require.NoError(t, err)
	require.Greater(t, len(der), 4096)
	return der
}

func TestWorkloadCALazy(t *testing.T) {
	e := storeSetup(t)
	assert.Zero(t, e.count(t, "SELECT count(*) FROM workload_ca"), "no CA before the first use")
	var wg sync.WaitGroup
	pems := make([][]byte, 8)
	for i := range pems {
		wg.Go(func() {
			p, err := e.svc.WorkloadCA(e.ctx, e.p)
			assert.NoError(t, err)
			pems[i] = p
		})
	}
	wg.Wait()
	for _, p := range pems {
		assert.Equal(t, pems[0], p, "every caller gets the one CA")
	}
	ca := parseCert(t, pems[0])
	pub, ok := ca.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok)
	assert.Equal(t, elliptic.P256(), pub.Curve)
	assert.True(t, ca.IsCA)
	assert.True(t, ca.MaxPathLenZero)
	assert.Zero(t, ca.MaxPathLen)
	assert.Equal(t, x509.KeyUsageCertSign, ca.KeyUsage&x509.KeyUsageCertSign)
	assert.Equal(t, "werbot workload CA", ca.Subject.CommonName)
	assert.Equal(t, []string{"werbot:" + e.f.OrgID.String()}, ca.Subject.Organization)
	assert.WithinDuration(t, time.Now().AddDate(10, 0, 0), ca.NotAfter, 2*time.Minute)
	require.NoError(t, ca.CheckSignatureFrom(ca))

	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM workload_ca"))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'workload_ca.create' AND actor_kind = 'user' AND data->>'org_id' = $1",
		e.f.OrgID.String()), "only the insert is audited")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'workload_ca.create' AND data::text LIKE '%PRIVATE%'"))
	var ct []byte
	var keyID string
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT ciphertext, key_id FROM workload_ca WHERE org_id = $1", e.f.OrgID).Scan(&ct, &keyID))
	der, err := orgKeys(t, e.pool, e.box).Open(t.Context(), e.f.OrgID, ct, keyID)
	require.NoError(t, err, "the key opens only with the key of the organization")
	key, err := x509.ParsePKCS8PrivateKey(der)
	require.NoError(t, err)
	assert.True(t, key.(*ecdsa.PrivateKey).PublicKey.Equal(pub), "the sealed key is the CA key")
	assert.False(t, bytes.Contains(ct, der), "the key is never stored in clear")

	orgB := dbtest.Org(t, e.pool)
	pB := principal.Principal{UserID: dbtest.User(t, e.pool, orgB, principal.RoleOwner), OrgID: orgB, Role: principal.RoleOwner}
	other, err := e.svc.WorkloadCA(principal.With(context.Background(), pB), pB)
	require.NoError(t, err)
	assert.NotEqual(t, pems[0], other, "each organization has its own CA")
}

func TestIssueWorkloadCert(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	st, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "cert"))
	require.NoError(t, err)
	keyed, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("keyed", "key"))
	require.NoError(t, err)
	org, pool, inst := e.f.OrgID, e.f.GatewayID, uuid.New()
	now := time.Now().Truncate(time.Second)
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ctx := context.Background()

	certPEM, exp, err := e.svc.IssueWorkloadCert(ctx, org, pool, inst, st.ID, csr(t, p256), now)
	require.NoError(t, err)
	leaf := parseCert(t, certPEM)
	assert.Equal(t, "gateway:"+pool.String(), leaf.Subject.CommonName, "the CSR subject is ignored")
	assert.Equal(t, []string{"werbot:" + org.String()}, leaf.Subject.Organization)
	assert.Equal(t, []string{inst.String()}, leaf.Subject.OrganizationalUnit)
	assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, leaf.ExtKeyUsage)
	assert.Equal(t, x509.KeyUsageDigitalSignature, leaf.KeyUsage)
	assert.False(t, leaf.IsCA)
	assert.Equal(t, time.Hour, credential.WorkloadCertTTL)
	assert.WithinDuration(t, now.Add(time.Hour), leaf.NotAfter, 0)
	assert.WithinDuration(t, leaf.NotAfter, exp, 0)
	assert.WithinDuration(t, now.Add(-time.Minute), leaf.NotBefore, 0)
	assert.True(t, leaf.PublicKey.(*ecdsa.PublicKey).Equal(&p256.PublicKey))
	assert.GreaterOrEqual(t, leaf.SerialNumber.BitLen(), 64)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'workload_ca.create' AND actor_kind = 'gateway'"))
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE target_type = 'workload_cert' OR action LIKE '%cert.issue%'"), "an issue is not audited")

	caPEM, err := e.svc.WorkloadCA(e.ctx, e.p)
	require.NoError(t, err)
	require.NoError(t, leaf.CheckSignatureFrom(parseCert(t, caPEM)), "the organization's CA signs the leaf")
	orgB := dbtest.Org(t, e.pool)
	pB := principal.Principal{UserID: dbtest.User(t, e.pool, orgB, principal.RoleOwner), OrgID: orgB, Role: principal.RoleOwner}
	caB, err := e.svc.WorkloadCA(principal.With(context.Background(), pB), pB)
	require.NoError(t, err)
	assert.Error(t, leaf.CheckSignatureFrom(parseCert(t, caB)), "another organization's CA does not")

	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	broken := csr(t, p256)
	broken[len(broken)-1] ^= 0xff
	for name, c := range map[string]struct {
		pool, store uuid.UUID
		csr         []byte
		want        error
	}{
		"p-384 key":        {pool, st.ID, csr(t, p384), credential.ErrWorkloadKey},
		"ed25519 key":      {pool, st.ID, csr(t, ed), credential.ErrWorkloadKey},
		"broken signature": {pool, st.ID, broken, apperr.ErrInvalidArgument},
		"not a csr":        {pool, st.ID, []byte("junk"), apperr.ErrInvalidArgument},
		"csr over 4096":    {pool, st.ID, bigCSR(t, p256), apperr.ErrInvalidArgument},
		"key method":       {pool, keyed.ID, csr(t, p256), apperr.ErrFailedPrecondition},
		"pool not offered": {e.f.OtherGatewayID, st.ID, csr(t, p256), apperr.ErrNotFound},
		"unknown store":    {pool, uuid.New(), csr(t, p256), apperr.ErrNotFound},
	} {
		got, _, err := e.svc.IssueWorkloadCert(ctx, org, c.pool, inst, c.store, c.csr, now)
		assert.ErrorIs(t, err, c.want, name)
		assert.Nil(t, got, name)
	}
	_, _, err = e.svc.IssueWorkloadCert(ctx, org, pool, inst, st.ID, broken, now)
	assert.NotErrorIs(t, err, credential.ErrWorkloadKey, "a bad signature is not a key error")
	_, _, err = e.svc.IssueWorkloadCert(ctx, orgB, pool, inst, st.ID, csr(t, p256), now)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "another organization's store")
}

// TestWorkloadCANeverOpensKey: reading the public CA never opens the sealed
// key, so it works even when the key cannot open; only an issue needs it.
func TestWorkloadCANeverOpensKey(t *testing.T) {
	e := storeSetup(t)
	e.svc.License = grant(true, true)
	st, err := e.svc.CreateSecretStore(e.ctx, e.p, e.fake("main", "cert"))
	require.NoError(t, err)
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ctx, now := context.Background(), time.Now()
	_, _, err = e.svc.IssueWorkloadCert(ctx, e.f.OrgID, e.f.GatewayID, uuid.New(), st.ID, csr(t, p256), now)
	require.NoError(t, err, "control: the key opens")
	caPEM, err := e.svc.WorkloadCA(e.ctx, e.p)
	require.NoError(t, err)

	_, err = e.sys.Exec(context.Background(), "UPDATE workload_ca SET ciphertext = 'broken' WHERE org_id = $1", e.f.OrgID)
	require.NoError(t, err)
	again, err := e.svc.WorkloadCA(e.ctx, e.p)
	require.NoError(t, err, "the public CA reads without the key")
	assert.Equal(t, caPEM, again)
	cert, _, err := e.svc.IssueWorkloadCert(ctx, e.f.OrgID, e.f.GatewayID, uuid.New(), st.ID, csr(t, p256), now)
	assert.Error(t, err, "an issue needs the key")
	assert.Nil(t, cert)
}
