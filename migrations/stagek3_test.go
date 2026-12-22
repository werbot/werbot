package migrations_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

// TestMigrationOIDCAppClient: 01040 adds the confidential OIDC client of an
// application: one per resource of the same organization, 1 to 10 redirect
// URIs, PKCE on unless switched off; it goes with its resource.
func TestMigrationOIDCAppClient(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	insert := func(resource uuid.UUID, clientID string, uris int) error {
		list := make([]string, uris)
		for i := range list {
			list[i] = fmt.Sprintf("https://app.example.test/cb%d", i)
		}
		_, err := pool.Exec(ctx, `INSERT INTO oidc_app_client (org_id, resource_id, client_id, secret_ciphertext, key_id, redirect_uris)
			VALUES ($1, $2, $3, '\x00', 'k', $4)`, f.OrgID, resource, clientID, list)
		return err
	}
	resource := func(org uuid.UUID) uuid.UUID { return dbtest.Resource(t, pool, org, uuid.NewString(), nil) }

	require.NoError(t, insert(f.ResourceID, "wapp_a", 1), "positive control: one redirect URI")
	require.NoError(t, insert(resource(f.OrgID), "wapp_b", 10), "positive control: ten redirect URIs")
	pgCode(t, insert(resource(f.OrgID), "wapp_c", 0), "23514")
	pgCode(t, insert(resource(f.OrgID), "wapp_c", 11), "23514")
	pgCode(t, insert(f.ResourceID, "wapp_c", 1), "23505")
	pgCode(t, insert(resource(f.OrgID), "wapp_a", 1), "23505")
	pgCode(t, insert(resource(dbtest.Org(t, pool)), "wapp_c", 1), "23503")
	for _, column := range []string{"secret_ciphertext", "key_id"} {
		_, err := pool.Exec(ctx, "UPDATE oidc_app_client SET "+column+" = NULL WHERE client_id = 'wapp_a'")
		pgCode(t, err, "23502")
	}
	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM oidc_app_client WHERE pkce AND rotated_at IS NULL"), "PKCE is on by default")
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM pg_constraint WHERE conname = 'oidc_app_client_id_org_id_key' AND contype = 'u'"), "target of composite foreign keys")

	_, err := pool.Exec(ctx, "DELETE FROM resource WHERE id = $1", f.ResourceID)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM oidc_app_client WHERE client_id = 'wapp_a'"), "the client goes with its resource")
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM oidc_app_client"), "the other client stays")
}

// TestMigrationOIDCAppAuthRequest: rows of an older schema stay through 01040,
// which adds the kind app and a nullable nonce; down removes the app requests
// and the column and keeps the CHECK list.
func TestMigrationOIDCAppAuthRequest(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbtest.Empty(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	sqlDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Migrate(ctx, sqlDB, subset(t, func(v int) bool { return v < 1040 })))

	request := func(kind string) error {
		_, err := pool.Exec(ctx, `INSERT INTO oauth_auth_request (client_id, client_kind, redirect_uri, code_challenge, scopes, expires_at)
			VALUES ('c', $1, 'https://app.example.test/cb', '', '{openid}', now() + interval '1 minute')`, kind)
		return err
	}
	require.NoError(t, request("cli"), "positive control: the old kinds")
	require.NoError(t, request("cimd"))
	pgCode(t, request("app"), "23514")

	require.NoError(t, db.Migrate(ctx, sqlDB, migrations.FS))
	const kinds = "CHECK ((client_kind = ANY (ARRAY['cli'::text, 'cimd'::text, 'app'::text])))"
	const nonce = "SELECT count(*) FROM information_schema.columns WHERE table_name = 'oauth_auth_request' AND column_name = 'nonce' AND is_nullable = 'YES'"
	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM oauth_auth_request WHERE nonce IS NULL"), "the old rows stay")
	assert.Equal(t, kinds, constraintDefs(t, pool, "oauth_auth_request")["oauth_auth_request_client_kind_check"])
	require.NoError(t, request("app"))
	_, err = pool.Exec(ctx, "UPDATE oauth_auth_request SET nonce = 'n' WHERE client_kind = 'app'")
	require.NoError(t, err)
	pgCode(t, request("bogus"), "23514")

	p := provider22(t, pool)
	_, err = p.DownTo(ctx, 1020)
	require.NoError(t, err)
	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM oauth_auth_request"), "only the app requests are gone")
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM oauth_auth_request WHERE client_kind = 'app'"))
	assert.Zero(t, count22(t, pool, nonce))
	assert.False(t, tableExists(t, sqlDB, "oidc_app_client"))
	assert.Equal(t, kinds, constraintDefs(t, pool, "oauth_auth_request")["oauth_auth_request_client_kind_check"], "down keeps the CHECK list")

	_, err = p.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, nonce), "up again")
	assert.True(t, tableExists(t, sqlDB, "oidc_app_client"), "up again")
}

// TestMigrationSAMLIdPKey: 01041 adds the SAML signing key of an organization:
// one per organization, the next key is all three columns or none; it goes with
// its organization.
func TestMigrationSAMLIdPKey(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	other := dbtest.Org(t, pool)

	insert := func(org uuid.UUID) error {
		_, err := pool.Exec(ctx, `INSERT INTO saml_idp_key (org_id, cert_pem, key_ciphertext, key_id)
			VALUES ($1, 'c', '\x00', 'k')`, org)
		return err
	}
	next := func(cert, key, keyID any) error {
		_, err := pool.Exec(ctx, `UPDATE saml_idp_key SET next_cert_pem = $2, next_key_ciphertext = $3, next_key_id = $4
			WHERE org_id = $1`, f.OrgID, cert, key, keyID)
		return err
	}

	require.NoError(t, insert(f.OrgID), "positive control")
	require.NoError(t, insert(other))
	pgCode(t, insert(f.OrgID), "23505")
	pgCode(t, insert(uuid.New()), "23503")
	assert.Equal(t, 2, count22(t, pool, "SELECT count(*) FROM saml_idp_key WHERE rotated_at IS NULL AND next_key_id IS NULL"))

	require.NoError(t, next("c", []byte{0}, "k"), "positive control: the whole next key")
	require.NoError(t, next(nil, nil, nil), "positive control: no next key")
	for _, partial := range [][3]any{
		{"c", nil, nil}, {nil, []byte{0}, nil}, {nil, nil, "k"},
		{"c", []byte{0}, nil}, {"c", nil, "k"}, {nil, []byte{0}, "k"},
	} {
		pgCode(t, next(partial[0], partial[1], partial[2]), "23514")
	}
	for _, column := range []string{"cert_pem", "key_ciphertext", "key_id"} {
		_, err := pool.Exec(ctx, "UPDATE saml_idp_key SET "+column+" = NULL WHERE org_id = $1", f.OrgID)
		pgCode(t, err, "23502")
	}

	_, err := pool.Exec(ctx, "DELETE FROM organization WHERE id = $1", other)
	require.NoError(t, err)
	var owners []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT array_agg(org_id) FROM saml_idp_key").Scan(&owners))
	assert.Equal(t, []uuid.UUID{f.OrgID}, owners, "only the key of the deleted organization is gone")

	p := provider22(t, pool)
	_, err = p.DownTo(ctx, 1040)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM pg_class WHERE relname = 'saml_idp_key'"))
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM pg_class WHERE relname = 'oidc_app_client'"), "down removes only the SAML table")

	_, err = p.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM pg_class WHERE relname = 'saml_idp_key'"), "up again")
}
