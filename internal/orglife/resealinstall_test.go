package orglife

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResealAfterKeyRotation: with a new installation key the job wraps the
// data keys again and moves what an old server wrote. After it every value of
// the organizations opens without the previous key; those of accounts and of
// the installation keep their key ids and still need it.
func TestResealAfterKeyRotation(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	old := r.keys(t, r.box)
	_, err := Reseal(t.Context(), r.pool, old, r.a.ID)
	require.NoError(t, err) // A moved before the rotation, B is left
	before := r.installation(t)

	alone := newBox(t, 2)
	res, err := Reseal(t.Context(), r.pool, r.keys(t, alone), r.a.ID)
	require.ErrorIs(t, err, errOrgKey, "control: the previous key is still needed")
	assert.Zero(t, res)

	both := newBox(t, 2, 1)
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		_, err := Reseal(t.Context(), r.pool, r.keys(t, both), org)
		require.NoError(t, err)
	}
	c := r.client(t, r.keys(t, both), slog.New(slog.DiscardHandler))
	left, err := EnqueueReseal(t.Context(), r.pool, c, both.KeyID(), false)
	require.NoError(t, err)
	assert.Zero(t, left)
	assert.Equal(t, both.KeyID(), r.resealedKeyID(t))

	r.requireMoved(t, r.keys(t, alone), r.a)
	r.requireMoved(t, r.keys(t, alone), r.b)
	assert.Equal(t, before, r.installation(t))
	assert.NotContains(t, before, both.KeyID())
}

// installation gives the installation and the accounts a value in every sealed
// column, on the first call, and returns their rows as text.
func (r *rig) installation(t *testing.T) string {
	t.Helper()
	ct, id, err := r.box.Seal([]byte("installation"))
	require.NoError(t, err)
	r.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", r.a.Member, ct, id)
	r.exec(t, "INSERT INTO ca_key (id, ciphertext, key_id, cert_pem) VALUES (1, $1, $2, 'pem') ON CONFLICT DO NOTHING", ct, id)
	r.exec(t, "INSERT INTO signing_key (id, ciphertext, key_id, public_key) VALUES (1, $1, $2, decode(repeat('00', 32), 'hex')) ON CONFLICT DO NOTHING", ct, id)
	r.exec(t, `INSERT INTO oauth_signing_key (id, org_id, ciphertext, key_id, public_jwk, crypto_ciphertext, crypto_key_id,
			next_ciphertext, next_key_id, next_public_jwk, rotation_state, rotation_started_at)
		VALUES (1, $3, $1, $2, '{}', $1, $2, $1, $2, '{}', 'rotating', now()) ON CONFLICT DO NOTHING`, ct, id, r.a.ID)
	r.exec(t, `INSERT INTO river_job (kind, args, max_attempts, state, queue)
		SELECT 'send_email', jsonb_build_object('sealed', encode($1, 'base64'), 'key_id', $2::text), 25, 'available', 'email'
		WHERE NOT EXISTS (SELECT 1 FROM river_job WHERE kind = 'send_email')`, ct, id)
	return one[string](t, r, `SELECT (SELECT string_agg(x::text, ' ') FROM totp_secret x) || (SELECT x::text FROM ca_key x)
		|| (SELECT x::text FROM signing_key x) || (SELECT x::text FROM oauth_signing_key x) || (SELECT x::text FROM river_job x WHERE kind = 'send_email')`)
}

// TestResealLeavesInstallationSecrets: values of accounts and of the
// installation stay byte for byte, also where a row names an organization, and
// do not count as left.
func TestResealLeavesInstallationSecrets(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	k, before := r.keys(t, r.box), r.installation(t)
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		_, err := Reseal(t.Context(), r.pool, k, org)
		require.NoError(t, err)
	}
	r.requireMoved(t, k, r.a)
	assert.Equal(t, before, r.installation(t))
	left, err := EnqueueReseal(t.Context(), r.pool, r.client(t, k, slog.New(slog.DiscardHandler)), r.box.KeyID(), false)
	require.NoError(t, err)
	assert.Zero(t, left)
}
