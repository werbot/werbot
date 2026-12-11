package identity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/sshca"
)

// TestUserCANoStaleCache: replica A follows a user CA rotation that
// another replica finishes, without a restart. While rotating, the next key
// signs once oauth.RotationSettle has passed, and both keys are trusted.
func TestUserCANoStaleCache(t *testing.T) {
	a, pool, _ := newTestService(t)
	b := New(pool, nil, a.cfg)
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
