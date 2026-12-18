package migrations_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// insertStore inserts a secret_store row of org with the given values.
func insertStore(pool *pgxpool.Pool, org uuid.UUID, name, kind, method string, secret []byte, keyID any) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO secret_store (org_id, name, kind, address, auth_method, auth_secret_ciphertext, key_id)
		VALUES ($1, $2, $3, 'https://vault.example', $4, $5, $6)`, org, name, kind, method, secret, keyID)
	return err
}

// upsertCredential stores the primary credential of resource with the given value and ref.
func upsertCredential(pool *pgxpool.Pool, f dbtest.Fixture, resource uuid.UUID, kind string, ciphertext []byte, keyID, ref any) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, ref)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (resource_id, slot) DO UPDATE SET kind = EXCLUDED.kind, ciphertext = EXCLUDED.ciphertext,
			key_id = EXCLUDED.key_id, ref = EXCLUDED.ref`, f.OrgID, resource, kind, ciphertext, keyID, ref)
	return err
}

// TestMigrations25: secret_store checks its values, names are unique per
// organization; 00421 goes down only without refs or value-less rows; 00420–00421
// go down to 00402 and up again.
func TestMigrations25(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	_, err := provider22(t, owner).DownTo(ctx, 580) // the phase 3 checks; 00600 opens them (stage34_test.go)
	require.NoError(t, err)

	t.Run("secret_store checks", func(t *testing.T) {
		pgCode(t, insertStore(pool, f.OrgID, "main", "aws", "jwt", nil, nil), "23514")
		pgCode(t, insertStore(pool, f.OrgID, "Main", "vault", "jwt", nil, nil), "23514")
		pgCode(t, insertStore(pool, f.OrgID, "main", "vault", "ldap", nil, nil), "23514")
		pgCode(t, insertStore(pool, f.OrgID, "main", "vault", "approle", nil, nil), "23514")
		pgCode(t, insertStore(pool, f.OrgID, "main", "vault", "jwt", []byte{0}, "k"), "23514")
		pgCode(t, insertStore(pool, f.OrgID, "main", "vault", "token", []byte{0}, nil), "23514")
		_, err := pool.Exec(ctx, `INSERT INTO secret_store (org_id, name, kind, address, auth_method, kv_mounts)
			VALUES ($1, 'main', 'vault', 'https://v', 'jwt', '[]')`, f.OrgID)
		pgCode(t, err, "23514")
		require.NoError(t, insertStore(pool, f.OrgID, "main", "vault", "jwt", nil, nil))
		require.NoError(t, insertStore(pool, f.OrgID, "ar", "vault", "approle", []byte{0}, "k"))
		pgCode(t, insertStore(pool, f.OrgID, "main", "vault", "kubernetes", nil, nil), "23505")
		require.NoError(t, insertStore(pool, dbtest.Org(t, pool), "main", "vault", "jwt", nil, nil), "names are unique per organization")
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM secret_store WHERE name = 'main' AND namespace = '' AND ca_pem = ''
			AND kv_mounts = '{}' AND auth_config = '{}' AND pool_ids = '{}' AND org_id = '`+f.OrgID.String()+`'`))
	})

	t.Run("00421 down refuses while refs exist", func(t *testing.T) {
		pr := provider22(t, owner)
		ref := dbtest.Resource(t, pool, f.OrgID, "ref", nil)
		require.NoError(t, upsertCredential(pool, f, ref, "password", nil, nil, "vault://main/kv/app#password"))
		_, err := pr.DownTo(ctx, 420)
		require.ErrorContains(t, err, "credential refs exist")

		require.NoError(t, upsertCredential(pool, f, ref, "ssh_ca", nil, nil, nil))
		_, err = pr.DownTo(ctx, 420)
		require.ErrorContains(t, err, "credential refs exist", "a value-less row cannot get NOT NULL back")

		_, err = pool.Exec(ctx, `DELETE FROM credential WHERE resource_id = $1`, ref)
		require.NoError(t, err)
		_, err = pr.DownTo(ctx, 402)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_class WHERE relname LIKE 'secret_store%'`))
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'credential' AND column_name = 'ref'`))
		assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_trigger WHERE tgname = 'credential_org_changed'`))
		assert.Equal(t, 2, count22(t, pool, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'credential' AND column_name IN ('ciphertext', 'key_id') AND is_nullable = 'NO'`))

		_, err = pr.Up(ctx)
		require.NoError(t, err)
		require.NoError(t, insertStore(pool, f.OrgID, "main", "vault", "jwt", nil, nil))
		require.NoError(t, upsertCredential(pool, f, ref, "password", nil, nil, "vault://main/kv/app#password"))
	})
}

// TestCredentialValueXorRef: a credential holds exactly one of a sealed value
// and a vault:// ref (ssh_ca may hold neither); rows from before 00421 keep
// their value.
func TestCredentialValueXorRef(t *testing.T) {
	pool := ownerDB(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	pr := provider22(t, pool)
	_, err := pr.DownTo(ctx, 402)
	require.NoError(t, err)
	require.NoError(t, insertLegacyCredential(pool, f), "legacy row")
	_, err = pr.UpTo(ctx, 580) // the phase 3 ref check; 00600 opens it (stage34_test.go)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM credential WHERE resource_id = '`+f.ResourceID.String()+`'
		AND ciphertext = '\x0102' AND key_id = 'k1' AND ref IS NULL`), "legacy row keeps its value")

	res := dbtest.Resource(t, pool, f.OrgID, "xor", nil)
	pgCode(t, upsertCredential(pool, f, res, "password", []byte{1}, "k", "vault://main/s/p#k"), "23514")
	pgCode(t, upsertCredential(pool, f, res, "password", nil, nil, nil), "23514")
	pgCode(t, upsertCredential(pool, f, res, "password", nil, nil, "http://x"), "23514")
	pgCode(t, upsertCredential(pool, f, res, "password", nil, nil, "vault://"+strings.Repeat("x", 1017)), "23514")
	pgCode(t, upsertCredential(pool, f, res, "password", []byte{1}, nil, nil), "23514")
	pgCode(t, upsertCredential(pool, f, res, "password", nil, "k", "vault://main/s/p#k"), "23514")
	pgCode(t, upsertCredential(pool, f, res, "ssh_ca", nil, "k", nil), "23514")
	require.NoError(t, upsertCredential(pool, f, res, "password", nil, nil, "vault://"+strings.Repeat("x", 1016)), "1024 bytes fit")
	require.NoError(t, upsertCredential(pool, f, res, "password", nil, nil, "vault://main/s/p#k"))
	require.NoError(t, upsertCredential(pool, f, res, "ssh_ca", nil, nil, nil))
	require.NoError(t, upsertCredential(pool, f, res, "password", []byte{1}, "k", nil))
}

// insertLegacyCredential stores a primary credential of f.ResourceID with the pre-00421 columns.
func insertLegacyCredential(pool *pgxpool.Pool, f dbtest.Fixture) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id)
		VALUES ($1, $2, 'password', '\x0102', 'k1')`, f.OrgID, f.ResourceID)
	return err
}

// TestSecretStoreAndCredentialNotify: changes of secret_store and credential
// notify the organization.
func TestSecretStoreAndCredentialNotify(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, "LISTEN werbot_org_changed")
	require.NoError(t, err)

	require.NoError(t, insertStore(sys, f.OrgID, "main", "vault", "jwt", nil, nil))
	require.NoError(t, upsertCredential(sys, f, f.ResourceID, "password", []byte{1}, "k", nil))
	for _, q := range []string{
		`UPDATE secret_store SET pool_ids = ARRAY[gen_random_uuid()] WHERE org_id = $1`,
		`UPDATE credential SET ciphertext = NULL, key_id = NULL, ref = 'vault://main/kv/app#password' WHERE org_id = $1`,
		`DELETE FROM credential WHERE org_id = $1`,
		`DELETE FROM secret_store WHERE org_id = $1`,
	} {
		_, err = sys.Exec(ctx, q, f.OrgID)
		require.NoError(t, err)
	}

	other := dbtest.Org(t, pool) // marks the end: notifications arrive in commit order
	got := 0
	for {
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		n, err := conn.Conn().WaitForNotification(wctx)
		cancel()
		require.NoError(t, err)
		if n.Payload == other.String() {
			break
		}
		assert.Equal(t, f.OrgID.String(), n.Payload)
		got++
	}
	assert.Equal(t, 6, got)
}
