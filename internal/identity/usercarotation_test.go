package identity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// TestUserCANoStaleCache: replica A follows a user CA rotation that
// another replica finishes, without a restart. While rotating, the next key
// signs once oauth.RotationSettle has passed, and both keys are trusted.
func TestUserCANoStaleCache(t *testing.T) {
	a, pool, _ := newTestService(t)
	b := New(a.pool, nil, a.cfg)
	ctx := context.Background()
	org := seedOrg(t, pool, "Acme")
	signer := func() string {
		t.Helper()
		ca, err := a.UserCA(ctx, org)
		require.NoError(t, err)
		return sshca.AuthorizedKey(ca.PublicKey())
	}
	old := signer()

	next := rotateCA(t, b, pool, org, CAPurposeUser)
	assert.Equal(t, old, signer(), "the current key signs until the rotation settles")
	keys, err := a.UserCAPublicKeys(ctx, org)
	require.NoError(t, err)
	assert.Equal(t, []string{old, next}, keys, "both keys are trusted while rotating")

	_, err = pool.Exec(ctx, `UPDATE org_ca SET rotation_started_at = now() - interval '59 seconds'
		WHERE org_id = $1 AND purpose = 'user'`, org)
	require.NoError(t, err)
	assert.Equal(t, old, signer(), "the current key signs for the whole RotationSettle")
	_, err = pool.Exec(ctx, `UPDATE org_ca SET rotation_started_at = now() - interval '61 seconds'
		WHERE org_id = $1 AND purpose = 'user'`, org)
	require.NoError(t, err)
	assert.Equal(t, next, signer(), "the next key signs once the rotation settled")

	_, err = pool.Exec(ctx, `UPDATE org_ca SET generation = generation + 1, ciphertext = next_ciphertext, key_id = next_key_id,
		public_key = next_public_key, next_ciphertext = NULL, next_key_id = NULL, next_public_key = NULL,
		rotation_state = 'standby', rotation_started_at = NULL WHERE org_id = $1 AND purpose = 'user'`, org)
	require.NoError(t, err, "replica B finishes the rotation")
	assert.Equal(t, next, signer())
	keys, err = a.UserCAPublicKeys(ctx, org)
	require.NoError(t, err)
	assert.Equal(t, []string{next}, keys)

	rotateCA(t, b, pool, org, CAPurposeUser)
	_, err = pool.Exec(ctx, `UPDATE org_ca SET next_ciphertext = NULL, next_key_id = NULL, next_public_key = NULL,
		rotation_state = 'standby', rotation_started_at = NULL, generation = generation + 1 WHERE org_id = $1 AND purpose = 'user'`, org)
	require.NoError(t, err)
	assert.Equal(t, next, signer(), "no stale next key after the rotation is dropped")
}

// TestUserCARotation: the user CA rotates into a key store through
// StartRotation; Finish waits until certificates of the previous key expired
// (RotationSettle + UserCertTTL) unless forced.
func TestUserCARotation(t *testing.T) {
	s := newCLIStand(t)
	s.svc.cfg.KeyStores = newStoreRig(t).reg
	ctx := context.Background()
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", "owner")
	p := s.asBearer(t, s.cliLogin(t, org, alice).AccessToken, "owner")
	_, pub := newEd25519(t, "")
	issued := func() string {
		t.Helper()
		cert, err := s.svc.IssueUserCert(ctx, p, pub)
		require.NoError(t, err)
		return checkCert(t, cert)
	}
	old := issued()

	ca, err := s.svc.StartRotation(ctx, p, CAPurposeUser, "test")
	require.NoError(t, err)
	assert.Equal(t, CAPurposeUser, ca.Purpose)
	assert.Equal(t, "test", ca.NextKeyStore)
	assert.Zero(t, ca.HostsPending, "hosts hold no user CA key")
	shiftRotationStart(t, s.pool, org, CAPurposeUser, "30 seconds")
	assert.Equal(t, old, issued(), "the current key signs until the rotation settles")
	shiftRotationStart(t, s.pool, org, CAPurposeUser, "61 seconds")
	assert.Equal(t, ca.NextPublicKey, issued(), "the store key signs once settled")
	keys, err := s.svc.UserCAPublicKeys(ctx, org)
	require.NoError(t, err)
	assert.Equal(t, []string{old, ca.NextPublicKey}, keys)

	shiftRotationStart(t, s.pool, org, CAPurposeUser, "1 hour")
	_, err = s.svc.FinishRotation(ctx, p, CAPurposeUser, false)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, "user certificates signed by the previous key are still valid: failed precondition")
	shiftRotationStart(t, s.pool, org, CAPurposeUser, "1 hour 2 minutes")
	done, err := s.svc.FinishRotation(ctx, p, CAPurposeUser, false)
	require.NoError(t, err)
	assert.Equal(t, CA{Purpose: CAPurposeUser, Generation: 2, PublicKey: ca.NextPublicKey, RotationState: "standby", KeyStore: "test"}, done)
	assert.Equal(t, ca.NextPublicKey, issued())
	_, _, data := lastAudit(t, s.pool, org, "ca.rotation.finish")
	assert.JSONEq(t, `{"purpose": "user", "generation": 2, "force": false, "key_store": "test"}`, data)

	_, err = s.svc.StartRotation(ctx, p, CAPurposeUser, "")
	require.NoError(t, err)
	done, err = s.svc.FinishRotation(ctx, p, CAPurposeUser, true)
	require.NoError(t, err, "force finishes at once")
	assert.Equal(t, 3, done.Generation)
}
