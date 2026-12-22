package identity

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// rotateCA puts the CA of purpose into rotation with a new sealed key, as
// StartRotation will, and returns the next key.
func rotateCA(t *testing.T, svc *Service, pool *pgxpool.Pool, org uuid.UUID, purpose string) string {
	t.Helper()
	ct, keyID, pub, err := svc.sealNewCAKey(context.Background(), org)
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(), `UPDATE org_ca SET next_ciphertext = $3, next_key_id = $4, next_public_key = $5,
		rotation_state = 'rotating', rotation_started_at = now() WHERE org_id = $1 AND purpose = $2`, org, purpose, ct, keyID, pub)
	require.NoError(t, err)
	return pub
}

func newHostKey(t testing.TB) ssh.PublicKey {
	t.Helper()
	pk, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pub, err := ssh.NewPublicKey(pk)
	require.NoError(t, err)
	return pub
}

// Every replica's first use converges on one sealed key per organization and
// purpose; target, host and user CAs are distinct keys.
func TestOrgCALazyOnce(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx := context.Background()
	org, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")

	targets, hosts := make([][]string, 8), make([][]string, 8)
	var wg sync.WaitGroup
	for i := range targets {
		wg.Go(func() { // a fresh Service each: replicas with empty caches
			var err error
			targets[i], hosts[i], err = New(svc.pool, nil, svc.cfg).CAKeys(ctx, org)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	require.Len(t, targets[0], 1)
	require.Len(t, hosts[0], 1)
	for i := range targets {
		assert.Equal(t, targets[0], targets[i])
		assert.Equal(t, hosts[0], hosts[i])
	}
	user, err := svc.UserCAPublicKeys(ctx, org)
	require.NoError(t, err)
	assert.NotEqual(t, targets[0][0], hosts[0][0])
	assert.NotEqual(t, user[0], targets[0][0])
	assert.NotEqual(t, user[0], hosts[0][0])

	rows, err := pool.Query(ctx, "SELECT purpose, ciphertext, key_id, public_key FROM org_ca WHERE org_id = $1 ORDER BY purpose", org)
	require.NoError(t, err)
	var purposes []string
	for rows.Next() {
		var purpose, keyID, pub string
		var ct []byte
		require.NoError(t, rows.Scan(&purpose, &ct, &keyID, &pub))
		purposes = append(purposes, purpose)
		seed, err := svc.cfg.Keys.Open(ctx, org, ct, keyID)
		require.NoError(t, err)
		require.Len(t, seed, ed25519.SeedSize)
		if bytes.Contains(ct, seed) {
			t.Fatal("ciphertext holds the CA seed in clear")
		}
		sealed, err := ssh.NewPublicKey(ed25519.NewKeyFromSeed(seed).Public())
		require.NoError(t, err)
		assert.Equal(t, pub, authorizedLine(sealed), purpose)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{CAPurposeHost, CAPurposeTarget, CAPurposeUser}, purposes)

	otherTarget, otherHost, err := svc.CAKeys(ctx, other)
	require.NoError(t, err)
	assert.NotEqual(t, targets[0], otherTarget, "each organization has its own target CA")
	assert.NotEqual(t, hosts[0], otherHost, "each organization has its own host CA")
}

// The snapshot reads host CA keys without creating the CA.
func TestHostCAPublicKeysNoCreate(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx := context.Background()
	org := seedOrg(t, pool, "Acme")

	keys, err := svc.HostCAPublicKeys(ctx, org)
	require.NoError(t, err)
	assert.Empty(t, keys)
	assert.NotNil(t, keys)
	var n int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM org_ca WHERE org_id = $1", org).Scan(&n))
	assert.Zero(t, n, "HostCAPublicKeys created a CA")

	_, host, err := svc.CAKeys(ctx, org)
	require.NoError(t, err)
	keys, err = svc.HostCAPublicKeys(ctx, org)
	require.NoError(t, err)
	assert.Equal(t, host, keys)

	next := rotateCA(t, svc, pool, org, CAPurposeHost)
	keys, err = svc.HostCAPublicKeys(ctx, org)
	require.NoError(t, err)
	assert.Equal(t, []string{host[0], next}, keys, "a rotating host CA hands both keys")
	target, hostKeys, err := svc.CAKeys(ctx, org)
	require.NoError(t, err)
	assert.Len(t, target, 1, "the target CA is not rotating")
	assert.Equal(t, keys, hostKeys)
}

func TestSignHostCert(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx := context.Background()
	org := seedOrg(t, pool, "Acme")
	pub := newHostKey(t)
	principals := []string{"web-1.example.com", "10.0.0.5"}

	cert, gen, err := svc.SignHostCert(ctx, org, pub, principals, 42)
	require.NoError(t, err)
	_, host, err := svc.CAKeys(ctx, org)
	require.NoError(t, err)
	assert.Equal(t, 1, gen)
	assert.Equal(t, uint32(ssh.HostCert), cert.CertType)
	assert.Equal(t, host[0], authorizedLine(cert.SignatureKey))
	assert.Equal(t, principals, cert.ValidPrincipals)
	assert.Equal(t, uint64(42), cert.Serial)
	assert.Equal(t, pub.Marshal(), cert.Key.Marshal())

	next := rotateCA(t, svc, pool, org, CAPurposeHost)
	cert, gen, err = svc.SignHostCert(ctx, org, pub, principals, 42)
	require.NoError(t, err)
	assert.Equal(t, 2, gen, "a rotating host CA signs the next generation")
	assert.Equal(t, next, authorizedLine(cert.SignatureKey))
}

// A cached signer is keyed by its public key: a row whose sealed seed does
// not belong to its public key is refused, never served from the cache.
func TestCASignerKeyMismatch(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx, org := t.Context(), seedOrg(t, pool, "Acme")
	ct, keyID, _, err := svc.sealNewCAKey(ctx, org)
	require.NoError(t, err)
	_, _, otherPub, err := svc.sealNewCAKey(ctx, org)
	require.NoError(t, err)
	_, err = svc.caSigner(ctx, org, caKey{ciphertext: ct, keyID: &keyID, pub: otherPub})
	require.ErrorContains(t, err, "does not match its public key")
	_, ok := svc.cas.Load(otherPub)
	assert.False(t, ok)
}
