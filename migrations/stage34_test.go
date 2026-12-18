package migrations_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

// constraintDefs returns the definitions of the CHECK constraints of table
// by name.
func constraintDefs(t *testing.T, pool *pgxpool.Pool, table string) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = $1::regclass AND contype = 'c'`, table)
	require.NoError(t, err)
	defs := map[string]string{}
	for rows.Next() {
		var name, def string
		require.NoError(t, rows.Scan(&name, &def))
		defs[name] = def
	}
	require.NoError(t, rows.Err())
	return defs
}

// TestMigrations34: 00600 checks secret_store kinds, auth methods and
// credential refs by shape only (the material rule moves to code) and keeps
// secret ⇔ key_id; down refuses while non-vault stores or refs exist, else
// restores the phase 3 checks under their names.
func TestMigrations34(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	pr := provider22(t, owner)

	_, err := pr.DownTo(ctx, 580)
	require.NoError(t, err)
	p3Store, p3Cred := constraintDefs(t, pool, "secret_store"), constraintDefs(t, pool, "credential")
	_, err = pr.Up(ctx)
	require.NoError(t, err)

	require.NoError(t, insertStore(pool, f.OrgID, "aws", "aws_sm", "roles_anywhere", nil, nil), "module kind without a secret")
	require.NoError(t, insertStore(pool, f.OrgID, "ar", "vault", "approle", nil, nil), "material rule is in code")
	require.NoError(t, insertStore(pool, f.OrgID, "k32", "a"+strings.Repeat("b", 31), "jwt", nil, nil), "32-char kind fits")
	require.NoError(t, insertStore(pool, f.OrgID, "m32", "aws_sm", "a"+strings.Repeat("b", 31), nil, nil), "32-char method fits")
	violates(t, insertStore(pool, f.OrgID, "up", "AWS", "jwt", nil, nil), "23514", "secret_store_kind_check")
	violates(t, insertStore(pool, f.OrgID, "long", "a"+strings.Repeat("b", 32), "jwt", nil, nil), "23514", "secret_store_kind_check")
	violates(t, insertStore(pool, f.OrgID, "m", "vault", "Bad-Method", nil, nil), "23514", "secret_store_auth_method_check")
	violates(t, insertStore(pool, f.OrgID, "m33", "aws_sm", "a"+strings.Repeat("b", 32), nil, nil), "23514", "secret_store_auth_method_check")
	violates(t, insertStore(pool, f.OrgID, "nokey", "aws_sm", "static", []byte{0}, nil), "23514", "secret_store_check")
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_constraint
		WHERE conrelid = 'secret_store'::regclass AND pg_get_constraintdef(oid) LIKE '%approle%'`))

	res := dbtest.Resource(t, pool, f.OrgID, "ref", nil)
	require.NoError(t, upsertCredential(pool, f, res, "password", nil, nil, "vault://main/kv/app#password"))
	require.NoError(t, upsertCredential(pool, f, res, "password", nil, nil, "aws://"+strings.Repeat("x", 1018)), "1024 bytes fit")
	require.NoError(t, upsertCredential(pool, f, res, "password", nil, nil, "a234567890123456://x"), "16-char scheme fits")
	for _, ref := range []string{"AWS://x", "x", "aws:/x", "a234567890123456x://x", "aws://" + strings.Repeat("x", 1019)} {
		violates(t, upsertCredential(pool, f, res, "password", nil, nil, ref), "23514", "credential_ref_check")
	}
	require.NoError(t, upsertCredential(pool, f, res, "password", nil, nil, "vault://main/kv/app#password"))
	_, err = pool.Exec(ctx, `DELETE FROM secret_store WHERE kind = 'vault' AND auth_method = 'approle' AND auth_secret_ciphertext IS NULL`)
	require.NoError(t, err)

	_, err = pr.DownTo(ctx, 580)
	require.ErrorContains(t, err, "non-vault secret stores exist", "a non-vault store only")
	_, err = pool.Exec(ctx, `DELETE FROM secret_store WHERE kind <> 'vault'`)
	require.NoError(t, err)
	require.NoError(t, upsertCredential(pool, f, res, "password", nil, nil, "aws://main/db#password"))
	_, err = pr.DownTo(ctx, 580)
	require.ErrorContains(t, err, "non-vault secret stores exist", "a non-vault ref only")

	require.NoError(t, upsertCredential(pool, f, res, "password", nil, nil, "vault://main/kv/app#password"))
	_, err = pr.DownTo(ctx, 580)
	require.NoError(t, err)
	assert.Equal(t, p3Store, constraintDefs(t, pool, "secret_store"), "phase 3 checks under their names")
	assert.Equal(t, p3Cred, constraintDefs(t, pool, "credential"))
	violates(t, insertStore(pool, f.OrgID, "aws", "aws_sm", "jwt", nil, nil), "23514", "secret_store_kind_check")

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	require.NoError(t, insertStore(pool, f.OrgID, "aws", "aws_sm", "roles_anywhere", nil, nil), "up again")
}

// workloadCAInsert stores a workload CA row of org.
func workloadCAInsert(pool *pgxpool.Pool, org any) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO workload_ca (org_id, cert_pem, ciphertext, key_id)
		VALUES ($1, 'pem', '\x00', 'k')`, org)
	return err
}

// providerWith1141 opens a goose provider over the migrations and a stand-in
// for the connector track's 01141_workload_ca.
func providerWith1141(t *testing.T, pool *pgxpool.Pool) *goose.Provider {
	t.Helper()
	fsys := fstest.MapFS{"01141_workload_ca.sql": {Data: []byte(`-- +goose Up
CREATE TABLE IF NOT EXISTS workload_ca (
    org_id uuid PRIMARY KEY REFERENCES organization(id) ON DELETE CASCADE,
    cert_pem text NOT NULL,
    ciphertext bytea NOT NULL,
    key_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
-- +goose Down
SELECT 1;
`)}}
	names, err := fs.Glob(migrations.FS, "*.sql")
	require.NoError(t, err)
	for _, name := range names {
		data, err := fs.ReadFile(migrations.FS, name)
		require.NoError(t, err)
		fsys[name] = &fstest.MapFile{Data: data}
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = sqlDB.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, fsys)
	require.NoError(t, err)
	return p
}

// TestWorkloadCATable: one workload CA per organization, gone with it; 00601
// keeps a table created by the connector track's 01141 and its down leaves
// the table while 01141 is applied.
func TestWorkloadCATable(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	require.NoError(t, workloadCAInsert(pool, f.OrgID))
	pgCode(t, workloadCAInsert(pool, f.OrgID), "23505")
	org := dbtest.Org(t, pool)
	require.NoError(t, workloadCAInsert(pool, org))
	_, err := pool.Exec(ctx, `DELETE FROM organization WHERE id = $1`, org)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM workload_ca`), "the row goes with its organization")

	const columns = `SELECT string_agg(column_name || ' ' || data_type || ' ' || is_nullable, ', ' ORDER BY column_name)
		FROM information_schema.columns WHERE table_name = 'workload_ca'`
	var schema string
	require.NoError(t, pool.QueryRow(ctx, columns).Scan(&schema))

	_, err = provider22(t, owner).DownTo(ctx, 600)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM pg_class WHERE relname = 'workload_ca'`), "down drops the table without 01141")

	pr := providerWith1141(t, owner)
	_, err = pr.ApplyVersion(ctx, 1141, true)
	require.NoError(t, err)
	require.NoError(t, workloadCAInsert(pool, f.OrgID))
	_, err = pr.ApplyVersion(ctx, 601, true)
	require.NoError(t, err, "00601 over the 01141 table")
	var got string
	require.NoError(t, pool.QueryRow(ctx, columns).Scan(&got))
	assert.Equal(t, schema, got)

	_, err = pr.ApplyVersion(ctx, 601, false)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM workload_ca`), "the table stays while 01141 is applied")
}
