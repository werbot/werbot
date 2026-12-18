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

// insertCA inserts an org_ca row; next is the next public key ("" for none).
func insertCA(pool *pgxpool.Pool, org uuid.UUID, purpose, state, next string) error {
	var nextKey, nextID, nextCT any
	var started any
	if next != "" {
		nextKey, nextID, nextCT, started = next, "k", []byte{0}, time.Now()
	}
	_, err := pool.Exec(context.Background(), `INSERT INTO org_ca (org_id, purpose, ciphertext, key_id, public_key,
		next_ciphertext, next_key_id, next_public_key, rotation_state, rotation_started_at)
		VALUES ($1, $2, '\x00', 'k', 'ssh-ed25519 cur', $3, $4, $5, $6, $7)`, org, purpose, nextCT, nextID, nextKey, state, started)
	return err
}

// insertHost inserts an ssh_host row of org with the given fingerprint, serial and principals.
func insertHost(pool *pgxpool.Pool, org uuid.UUID, fp string, serial int64, principals []string) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO ssh_host (org_id, hostname, principals, host_key, host_key_fingerprint,
		cert_serial, cert_expires_at, ca_generation) VALUES ($1, 'h', $2, 'ssh-ed25519 k', $3, $4, now() + interval '30 days', 1)`,
		org, principals, fp, serial)
	return err
}

// TestMigrations23: org_ca, host_join_token, ssh_host and host_renew_nonce
// check their values, keep serials unique per organization, follow their
// resource, token, creator and host, credential.kind accepts ssh_ca, and
// 00380–00382 go down to 00379 and up again.
func TestMigrations23(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	p := []string{"10.0.0.5"}

	t.Run("org_ca checks", func(t *testing.T) {
		pgCode(t, insertCA(pool, f.OrgID, "oauth", "standby", ""), "23514")
		pgCode(t, insertCA(pool, f.OrgID, "target", "rotating", ""), "23514")
		pgCode(t, insertCA(pool, f.OrgID, "target", "standby", "ssh-ed25519 next"), "23514")
		require.NoError(t, insertCA(pool, f.OrgID, "target", "standby", ""))
		require.NoError(t, insertCA(pool, f.OrgID, "host", "rotating", "ssh-ed25519 next"))
		pgCode(t, insertCA(pool, f.OrgID, "host", "standby", ""), "23505")
		var gen int
		require.NoError(t, pool.QueryRow(ctx, `SELECT generation FROM org_ca WHERE org_id = $1 AND purpose = 'target'`, f.OrgID).Scan(&gen))
		assert.Equal(t, 1, gen)
	})

	t.Run("ssh_host checks", func(t *testing.T) {
		pgCode(t, insertHost(pool, f.OrgID, "fp-0", 1, []string{}), "23514")
		pgCode(t, insertHost(pool, f.OrgID, "fp-0", 0, p), "23514")
		require.NoError(t, insertHost(pool, f.OrgID, "fp-1", 1, p))
		pgCode(t, insertHost(pool, f.OrgID, "fp-1", 2, p), "23505")
		pgCode(t, insertHost(pool, f.OrgID, "fp-2", 1, p), "23505") // serial taken in the organization
		require.NoError(t, insertHost(pool, dbtest.Org(t, pool), "fp-1", 1, p), "another organization may hold the same serial and key")
		assert.Equal(t, 2, count22(t, pool, `SELECT count(*) FROM ssh_host WHERE host_key_fingerprint = 'fp-1' AND expiry_notice_for IS NULL
			AND revoked_at IS NULL AND last_renewed_at > now() - interval '1 minute'`), "one host per organization, defaults set")
		other := dbtest.Org(t, pool)
		require.NoError(t, insertHost(pool, other, "fp-x", 9, p))
		_, err := pool.Exec(ctx, `UPDATE ssh_host SET resource_id = $1 WHERE org_id = $2`, f.ResourceID, other)
		pgCode(t, err, "23503") // a resource of another organization
	})

	t.Run("host_join_token checks", func(t *testing.T) {
		tok := func(name string, maxUses any, labels string) error {
			_, err := pool.Exec(ctx, `INSERT INTO host_join_token (org_id, name, token_hash, max_uses, labels, created_by)
				VALUES ($1, $2, $3, $4, $5::jsonb, $6)`, f.OrgID, name, []byte(uuid.NewString()), maxUses, labels, f.AdminID)
			return err
		}
		pgCode(t, tok("", nil, "{}"), "23514")
		pgCode(t, tok("t", 0, "{}"), "23514")
		pgCode(t, tok("t", nil, "[]"), "23514")
		require.NoError(t, tok("t", nil, "{}"))
		_, err := pool.Exec(ctx, `INSERT INTO host_join_token (org_id, name, token_hash) SELECT org_id, 'dup', token_hash FROM host_join_token`)
		pgCode(t, err, "23505")
		var uses int
		require.NoError(t, pool.QueryRow(ctx, `SELECT uses FROM host_join_token`).Scan(&uses))
		assert.Zero(t, uses)
	})

	t.Run("references", func(t *testing.T) {
		var host, tok uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM ssh_host WHERE org_id = $1 AND host_key_fingerprint = 'fp-1'`, f.OrgID).Scan(&host))
		require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM host_join_token WHERE org_id = $1`, f.OrgID).Scan(&tok))
		_, err := pool.Exec(ctx, `UPDATE ssh_host SET resource_id = $1, join_token_id = $2 WHERE id = $3`, f.ResourceID, tok, host)
		require.NoError(t, err)

		_, err = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.AdminID)
		require.NoError(t, err)
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM host_join_token WHERE created_by IS NULL`), "the token stays without its creator")
		_, err = pool.Exec(ctx, `DELETE FROM resource WHERE id = $1`, f.ResourceID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM host_join_token WHERE id = $1`, tok)
		require.NoError(t, err)
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM ssh_host WHERE host_key_fingerprint = 'fp-1' AND org_id = '`+f.OrgID.String()+
			`' AND resource_id IS NULL AND join_token_id IS NULL`), "the host stays without its resource and token")

		_, err = pool.Exec(ctx, `INSERT INTO host_renew_nonce (host_id, nonce, expires_at) VALUES ($1, '\x01', now() + interval '60 seconds')`, host)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM ssh_host WHERE id = $1`, host)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM host_renew_nonce`), "nonces go with the host")
	})

	t.Run("fixture", func(t *testing.T) {
		now := time.Now().Truncate(time.Second)
		id := f.SSHHost(t, pool, 42, now.Add(-time.Hour), now.Add(time.Hour))
		var serial int64
		var renewed, expires time.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT cert_serial, last_renewed_at, cert_expires_at FROM ssh_host WHERE id = $1 AND org_id = $2`,
			id, f.OrgID).Scan(&serial, &renewed, &expires))
		assert.Equal(t, int64(42), serial)
		assert.True(t, renewed.Equal(now.Add(-time.Hour)))
		assert.True(t, expires.Equal(now.Add(time.Hour)))
		f.SSHHost(t, pool, 43, now, now)
	})

	t.Run("goose down and up", func(t *testing.T) {
		cred := func(kind string) error {
			_, err := pool.Exec(ctx, `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot)
				VALUES ($1, $2, $3, '\x00', 'k', 'primary')`, f.OrgID, dbtest.Resource(t, pool, f.OrgID, uuid.NewString(), nil), kind)
			return err
		}
		pgCode(t, cred("bogus"), "23514")
		require.NoError(t, cred("ssh_ca"))
		require.NoError(t, cred("password"))

		pr := provider22(t, owner)
		_, err := pr.DownTo(ctx, 379)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_class WHERE relname IN ('org_ca', 'host_join_token', 'ssh_host', 'host_renew_nonce')`))
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM credential WHERE kind = 'ssh_ca'`), "ssh_ca rows are gone")
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM credential WHERE kind = 'password'`), "other kinds stay")
		pgCode(t, cred("ssh_ca"), "23514")
		require.NoError(t, cred("oauth_client_secret"))

		_, err = pr.Up(ctx)
		require.NoError(t, err)
		require.NoError(t, cred("ssh_ca"))
		require.NoError(t, insertHost(pool, f.OrgID, "fp-up", 7, p))
	})
}

// TestStage23Triggers: the organization is notified when a host CA appears or
// changes its keys and when a host is revoked or unrevoked; never for the
// target CA, other host CA columns or a renewal.
func TestStage23Triggers(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	host := f.SSHHost(t, pool, 5, time.Now(), time.Now().Add(time.Hour))

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, "LISTEN werbot_org_changed")
	require.NoError(t, err)
	expect := func(step string, notified bool) {
		t.Helper()
		wait := time.Second
		if notified {
			wait = 2 * time.Second
		}
		wctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		n, err := conn.Conn().WaitForNotification(wctx)
		if !notified {
			require.Error(t, err, step+": unexpected notification")
			return
		}
		require.NoError(t, err, step)
		assert.Equal(t, f.OrgID.String(), n.Payload, step)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}

	require.NoError(t, insertCA(sys, f.OrgID, "host", "standby", ""))
	expect("insert host CA", true)
	require.NoError(t, insertCA(sys, f.OrgID, "target", "standby", ""))
	expect("insert target CA", false)
	exec(`UPDATE org_ca SET created_at = now() - interval '1 day' WHERE org_id = $1 AND purpose = 'host'`, f.OrgID)
	expect("host CA created_at", false)
	exec(`UPDATE org_ca SET next_ciphertext = '\x00', next_key_id = 'k', next_public_key = 'ssh-ed25519 next',
		rotation_state = 'rotating', rotation_started_at = now() WHERE org_id = $1 AND purpose = 'host'`, f.OrgID)
	expect("host CA next key", true)
	exec(`UPDATE org_ca SET public_key = 'ssh-ed25519 new' WHERE org_id = $1 AND purpose = 'target'`, f.OrgID)
	expect("target CA key", false)
	exec(`UPDATE ssh_host SET last_renewed_at = now(), cert_expires_at = now() + interval '30 days' WHERE id = $1`, host)
	expect("host renewal", false)
	exec(`UPDATE ssh_host SET revoked_at = now() WHERE id = $1`, host)
	expect("host revoked", true)
}
