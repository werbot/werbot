package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// userCA is an org_ssh_ca row, or an org_ca 'user' row, as stored.
type userCA struct {
	Ciphertext []byte
	KeyID      string
	PublicKey  string
	CreatedAt  time.Time
}

func readUserCA(t *testing.T, pool *pgxpool.Pool, sql string, org uuid.UUID) (ca userCA) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), sql, org).Scan(&ca.Ciphertext, &ca.KeyID, &ca.PublicKey, &ca.CreatedAt))
	return ca
}

const (
	sshCASQL       = `SELECT ciphertext, key_id, public_key, created_at FROM org_ssh_ca WHERE org_id = $1`
	userCASQL      = `SELECT ciphertext, key_id, public_key, created_at FROM org_ca WHERE org_id = $1 AND purpose = 'user'`
	stage38Columns = `SELECT count(*) FROM information_schema.columns WHERE
		(table_name = 'org_ca' AND column_name IN ('key_store', 'key_ref', 'next_key_store', 'next_key_ref'))
		OR (table_name = 'oauth_signing_key' AND column_name IN ('generation', 'key_store', 'key_ref', 'org_id', 'next_ciphertext',
			'next_key_id', 'next_public_jwk', 'next_key_store', 'next_key_ref', 'rotation_state', 'rotation_started_at',
			'crypto_ciphertext', 'crypto_key_id'))
		OR (table_name = 'recording' AND column_name IN ('chunk_versions', 'manifest_version', 'retain_until'))`
)

// insertStoreCA inserts an org_ca row of org; ct/keyID are the built-in
// current key, store/ref the key-store one (nil for none).
func insertStoreCA(pool *pgxpool.Pool, org uuid.UUID, purpose string, ct, keyID, store, ref any) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO org_ca (org_id, purpose, ciphertext, key_id, key_store, key_ref, public_key)
		VALUES ($1, $2, $3, $4, $5, $6, 'ssh-ed25519 cur')`, org, purpose, ct, keyID, store, ref)
	return err
}

// rotateCA starts a rotation of org's purpose CA to a next key held by
// next_ciphertext/next_key_id (built-in) or next_key_store/next_key_ref.
func rotateCA(pool *pgxpool.Pool, org uuid.UUID, purpose string, ct, keyID, store, ref any) error {
	_, err := pool.Exec(context.Background(), `UPDATE org_ca SET next_ciphertext = $3, next_key_id = $4, next_key_store = $5,
		next_key_ref = $6, next_public_key = 'ssh-ed25519 next', rotation_state = 'rotating', rotation_started_at = now()
		WHERE org_id = $1 AND purpose = $2`, org, purpose, ct, keyID, store, ref)
	return err
}

// TestMigrationsStage38: 00680 moves the user CAs from org_ssh_ca into
// org_ca (purpose 'user') with their keys and times and lets org_ca keys
// live in a key store; 00681 does the same for the OAuth signing key and adds
// its rotation; 00682 adds recording versions and retention; down restores
// org_ssh_ca byte for byte and the phase 3 checks under their names.
func TestMigrationsStage38(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	other := dbtest.Org(t, pool)
	sess := f.StartSession(t, pool, f.MemberID)
	pr := provider22(t, owner)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}

	_, err := pr.DownTo(ctx, 679)
	require.NoError(t, err)
	p3CA, p3Key := constraintDefs(t, pool, "org_ca"), constraintDefs(t, pool, "oauth_signing_key")
	created := time.Now().Add(-48 * time.Hour).Truncate(time.Microsecond)
	for i, org := range []uuid.UUID{f.OrgID, other} {
		exec(`INSERT INTO org_ssh_ca (org_id, ciphertext, key_id, public_key, created_at) VALUES ($1, $2, $3, $4, $5)`,
			org, []byte{byte(i), 0xff}, "k"+string(rune('a'+i)), "ssh-ed25519 user"+string(rune('a'+i)), created)
	}
	before := []userCA{readUserCA(t, pool, sshCASQL, f.OrgID), readUserCA(t, pool, sshCASQL, other)}
	exec(`INSERT INTO oauth_signing_key (id, ciphertext, key_id, public_jwk) VALUES (1, '\x00', 'k', '{}')
		ON CONFLICT (id) DO NOTHING`)
	exec(`INSERT INTO recording (session_id, org_id, store) VALUES ($1, $2, 'fs')`, sess, f.OrgID)

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_class WHERE relname = 'org_ssh_ca'`), "org_ssh_ca is gone")
	assert.Equal(t, before, []userCA{readUserCA(t, pool, userCASQL, f.OrgID), readUserCA(t, pool, userCASQL, other)})
	assert.Equal(t, 2, count22(t, pool, `SELECT count(*) FROM org_ca WHERE purpose = 'user' AND generation = 1
		AND rotation_state = 'standby' AND key_ref IS NULL AND next_public_key IS NULL`))

	t.Run("org_ca checks", func(t *testing.T) {
		org := dbtest.Org(t, pool)
		require.NoError(t, insertStoreCA(pool, org, "target", nil, nil, "test", "ref-t"), "a key-store key")
		require.NoError(t, rotateCA(pool, org, "target", nil, nil, "test", "ref-n"), "into a key store")
		require.NoError(t, insertStoreCA(pool, org, "host", []byte{0}, "k", nil, nil), "a built-in key")
		require.NoError(t, rotateCA(pool, org, "host", []byte{0}, "k", nil, nil), "into a built-in key")
		const material = "org_ca_key_material"
		violates(t, insertStoreCA(pool, org, "user", []byte{0}, "k", "test", "r"), "23514", material)
		violates(t, insertStoreCA(pool, org, "user", nil, nil, nil, nil), "23514", material)
		violates(t, insertStoreCA(pool, org, "user", nil, nil, nil, "r"), "23514", material)
		violates(t, insertStoreCA(pool, org, "user", []byte{0}, nil, nil, nil), "23514", material)
		violates(t, insertStoreCA(pool, org, "oauth", []byte{0}, "k", nil, nil), "23514", "org_ca_purpose_check")
		require.NoError(t, insertStoreCA(pool, org, "user", []byte{0}, "k", nil, nil))
		const next = "org_ca_next_material"
		violates(t, rotateCA(pool, org, "user", nil, nil, nil, "r"), "23514", next)
		violates(t, rotateCA(pool, org, "user", []byte{0}, "k", "test", "r"), "23514", next)
		violates(t, rotateCA(pool, org, "user", []byte{0}, nil, nil, nil), "23514", next)
		violates(t, rotateCA(pool, org, "user", nil, nil, nil, nil), "23514", next)
		exec(`DELETE FROM organization WHERE id = $1`, org)
	})

	t.Run("org_ca trigger", func(t *testing.T) {
		org := dbtest.Org(t, pool)
		conn, err := pool.Acquire(ctx)
		require.NoError(t, err)
		defer conn.Release()
		_, err = conn.Exec(ctx, "LISTEN werbot_org_changed")
		require.NoError(t, err)
		wait := func(d time.Duration) (string, error) {
			wctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()
			n, err := conn.Conn().WaitForNotification(wctx)
			if err != nil {
				return "", err
			}
			return n.Payload, nil
		}

		require.NoError(t, insertStoreCA(pool, org, "user", []byte{0}, "k", nil, nil))
		_, err = wait(time.Second)
		require.Error(t, err, "inserting a user CA notifies")
		require.NoError(t, rotateCA(pool, org, "user", []byte{0}, "k", nil, nil))
		payload, err := wait(2 * time.Second)
		require.NoError(t, err, "a user CA next key does not notify")
		assert.Equal(t, org.String(), payload)
		exec(`DELETE FROM organization WHERE id = $1`, org)
	})

	t.Run("oauth_signing_key checks", func(t *testing.T) {
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM oauth_signing_key WHERE generation = 1 AND rotation_state = 'standby'
			AND key_ref IS NULL AND org_id IS NULL AND next_public_jwk IS NULL AND crypto_ciphertext IS NULL`))
		org := dbtest.Org(t, pool)
		toStore := `UPDATE oauth_signing_key SET ciphertext = NULL, key_id = NULL, key_store = 'test', key_ref = 'r', org_id = $1`
		_, err := pool.Exec(ctx, toStore, nil)
		violates(t, err, "23514", "oauth_key_org")
		_, err = pool.Exec(ctx, `UPDATE oauth_signing_key SET key_store = 'test', key_ref = 'r', org_id = $1`, org)
		violates(t, err, "23514", "oauth_key_material")
		_, err = pool.Exec(ctx, `UPDATE oauth_signing_key SET next_public_jwk = '{}'`)
		violates(t, err, "23514", "oauth_key_rotation")
		const rotate = `UPDATE oauth_signing_key SET next_ciphertext = '\x00', next_key_id = 'n', next_public_jwk = '{}',
			rotation_state = 'rotating', rotation_started_at = $1`
		exec(rotate, time.Now())
		exec(`UPDATE oauth_signing_key SET next_ciphertext = NULL, next_key_id = NULL, next_public_jwk = NULL,
			rotation_state = 'standby', rotation_started_at = NULL`)
		_, err = pool.Exec(ctx, rotate, nil)
		violates(t, err, "23514", "oauth_key_rotation")
		_, err = pool.Exec(ctx, `UPDATE oauth_signing_key SET crypto_ciphertext = '\x00'`)
		violates(t, err, "23514", "oauth_key_crypto")
		exec(`UPDATE oauth_signing_key SET crypto_ciphertext = '\x00', crypto_key_id = 'k'`)
		exec(toStore, org)
		_, err = pool.Exec(ctx, `DELETE FROM organization WHERE id = $1`, org)
		pgCode(t, err, "23001") // restrict_violation: ON DELETE RESTRICT
		exec(`UPDATE oauth_signing_key SET ciphertext = '\x00', key_id = 'k', key_store = NULL, key_ref = NULL, org_id = NULL,
			crypto_ciphertext = NULL, crypto_key_id = NULL`)
		exec(`DELETE FROM organization WHERE id = $1`, org)
	})

	t.Run("recording defaults", func(t *testing.T) {
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM recording WHERE chunk_versions = '{}'
			AND manifest_version IS NULL AND retain_until IS NULL`))
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM pg_indexes WHERE indexname = 'recording_retain_until'`))
	})

	_, err = pr.DownTo(ctx, 679)
	require.NoError(t, err)
	assert.Equal(t, before, []userCA{readUserCA(t, pool, sshCASQL, f.OrgID), readUserCA(t, pool, sshCASQL, other)}, "org_ssh_ca restored")
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM org_ssh_ca WHERE org_id NOT IN ('`+f.OrgID.String()+`', '`+other.String()+`')`))
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM org_ca WHERE purpose = 'user'`))
	assert.Equal(t, p3CA, constraintDefs(t, pool, "org_ca"), "phase 3 checks under their names")
	assert.Equal(t, p3Key, constraintDefs(t, pool, "oauth_signing_key"))
	assert.Zero(t, count22(t, pool, stage38Columns))
	pgCode(t, insertCA(pool, f.OrgID, "user", "standby", ""), "23514")

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, []userCA{readUserCA(t, pool, userCASQL, f.OrgID), readUserCA(t, pool, userCASQL, other)}, "up again")
	assert.Equal(t, 20, count22(t, pool, stage38Columns))
}

// TestDowngradeRefusedWithKeyStoreKeys: 00680 down refuses while an org_ca
// key (current or next) is in a key store or a user CA rotates, 00681 down
// while an OAuth key (current or next) is in a key store or the OAuth key
// rotates; the refused down changes nothing.
func TestDowngradeRefusedWithKeyStoreKeys(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	pr := provider22(t, owner)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	refused := func(to int64, want string, version int64) {
		t.Helper()
		_, err := pr.DownTo(ctx, to)
		require.ErrorContains(t, err, want)
		v, err := pr.GetDBVersion(ctx)
		require.NoError(t, err)
		assert.Equal(t, version, v, "the refused migration stays applied")
		_, err = pr.Up(ctx)
		require.NoError(t, err)
	}
	const inStore = "rotate them back to built-in keys before downgrade"

	require.NoError(t, insertStoreCA(pool, f.OrgID, "user", []byte{0}, "k", nil, nil))
	require.NoError(t, insertStoreCA(pool, f.OrgID, "host", []byte{0}, "k", nil, nil))
	require.NoError(t, rotateCA(pool, f.OrgID, "host", []byte{0}, "k", nil, nil))
	_, err := pr.DownTo(ctx, 679)
	require.NoError(t, err, "built-in keys and a rotating host CA go down")
	_, err = pr.Up(ctx)
	require.NoError(t, err)

	require.NoError(t, insertStoreCA(pool, f.OrgID, "target", nil, nil, "test", "ref-t"))
	refused(679, "org_ca: keys are in a key store; "+inStore, 680)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM org_ca WHERE key_ref = 'ref-t'`))
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM org_ca WHERE purpose = 'user'`))
	exec(`DELETE FROM org_ca WHERE purpose = 'target'`)

	require.NoError(t, insertStoreCA(pool, f.OrgID, "target", []byte{0}, "k", nil, nil))
	require.NoError(t, rotateCA(pool, f.OrgID, "target", nil, nil, "test", "ref-n"))
	refused(679, "org_ca: keys are in a key store; "+inStore, 680)
	exec(`DELETE FROM org_ca WHERE purpose = 'target'`)

	require.NoError(t, rotateCA(pool, f.OrgID, "user", []byte{0}, "k", nil, nil))
	refused(679, "org_ca: finish the user CA rotation before downgrade", 680)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM org_ca WHERE purpose = 'user' AND rotation_state = 'rotating'`))
	exec(`UPDATE org_ca SET next_ciphertext = NULL, next_key_id = NULL, next_public_key = NULL, rotation_state = 'standby',
		rotation_started_at = NULL WHERE purpose = 'user'`)

	exec(`INSERT INTO oauth_signing_key (id, ciphertext, key_id, public_jwk) VALUES (1, '\x00', 'k', '{}') ON CONFLICT (id) DO NOTHING`)
	exec(`UPDATE oauth_signing_key SET ciphertext = NULL, key_id = NULL, key_store = 'test', key_ref = 'ref-c', org_id = $1`, f.OrgID)
	refused(680, "oauth_signing_key: keys are in a key store; "+inStore, 681)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM oauth_signing_key WHERE key_ref = 'ref-c'`))
	exec(`UPDATE oauth_signing_key SET ciphertext = '\x00', key_id = 'k', key_store = NULL, key_ref = NULL, org_id = NULL`)

	exec(`UPDATE oauth_signing_key SET next_ciphertext = '\x00', next_key_id = 'n', next_public_jwk = '{}',
		rotation_state = 'rotating', rotation_started_at = now()`)
	refused(680, "oauth_signing_key: finish the OAuth key rotation before downgrade", 681)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM oauth_signing_key WHERE rotation_state = 'rotating' AND next_key_id = 'n'`))
	exec(`UPDATE oauth_signing_key SET next_ciphertext = NULL, next_key_id = NULL, next_public_jwk = NULL,
		rotation_state = 'standby', rotation_started_at = NULL`)

	exec(`UPDATE oauth_signing_key SET org_id = $1, next_key_store = 'test', next_key_ref = 'ref-o', next_public_jwk = '{}',
		rotation_state = 'rotating', rotation_started_at = now()`, f.OrgID)
	refused(680, "oauth_signing_key: keys are in a key store; "+inStore, 681)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM oauth_signing_key WHERE next_key_ref = 'ref-o'`))
	exec(`UPDATE oauth_signing_key SET org_id = NULL, next_key_store = NULL, next_key_ref = NULL, next_public_jwk = NULL,
		rotation_state = 'standby', rotation_started_at = NULL`)
	_, err = pr.DownTo(ctx, 679)
	require.NoError(t, err, "all keys built-in again")
}
