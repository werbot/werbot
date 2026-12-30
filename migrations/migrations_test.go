package migrations_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

// ownerDB is a fresh database whose pool runs as werbot_owner: tests that
// migrate down and up change the schema, and below 00760 only the owner has
// rights on the tables (dbtest fixtures then write as the owner too).
func ownerDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.New(t)
	return dbtest.OwnerPool(t, pool)
}

// rowsPool is a pool on the database of owner (ownerDB) for the rows of a
// test that migrates down and up; goose and DDL stay on owner. Each
// connection runs as the role that holds the rows at the schema version of
// the moment, as dbtest fixtures do: werbot_owner before 00760, werbot_system
// from 00760 on (00761 forces row-level security on the owner too).
func rowsPool(t *testing.T, owner *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := owner.Config()
	cfg.AfterConnect = nil
	cfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		_, err := conn.Exec(ctx, rowsRoleSQL)
		return err == nil, err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

const rowsRoleSQL = `SELECT set_config('role', CASE WHEN has_table_privilege('werbot_system', to_regclass('organization'), 'INSERT')
	THEN 'werbot_system' ELSE 'werbot_owner' END, false)`

func TestOrganizationIDIsUUIDv7(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	var version int
	require.NoError(t, sys.QueryRow(context.Background(),
		"INSERT INTO organization (name) VALUES ('acme') RETURNING uuid_extract_version(id)").Scan(&version))
	assert.Equal(t, 7, version)
}

func TestUUIDKeysDefaultToUUIDv7(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	rows, err := sys.Query(ctx, `SELECT table_name, column_default FROM information_schema.columns
		WHERE table_schema = 'public' AND column_name = 'id' AND data_type = 'uuid'`)
	require.NoError(t, err)
	defaults := map[string]string{}
	for rows.Next() {
		var table, def string
		require.NoError(t, rows.Scan(&table, &def))
		defaults[table] = def
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, defaults, "organization")
	assert.Contains(t, defaults, "audit_event")
	for table, def := range defaults {
		assert.Equal(t, "uuidv7()", def, table)
	}

	var version int
	require.NoError(t, sys.QueryRow(ctx,
		"INSERT INTO audit_event (actor_kind, action) VALUES ('system', 'test') RETURNING uuid_extract_version(id)").Scan(&version))
	assert.Equal(t, 7, version)
}

func TestRecordingMigrationsDownUp(t *testing.T) {
	pool := ownerDB(t)
	ctx := context.Background()
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)

	exists := func(table string) bool {
		var ok bool
		require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&ok))
		return ok
	}
	require.True(t, exists("recording") && exists("signing_key"))
	_, err = p.DownTo(ctx, 59)
	require.NoError(t, err)
	assert.False(t, exists("recording") || exists("signing_key"))
	_, err = p.Up(ctx)
	require.NoError(t, err)
	assert.True(t, exists("recording") && exists("signing_key"))
}

func TestMigrations6b(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	sqlDB := stdlib.OpenDBFromPool(owner)
	defer func() { _ = sqlDB.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)

	// A stage 5/6 session row survives 00080 and reads as a terminal session.
	// Seed runs first: dbtest.Org writes org_setting, which 00103 owns.
	f := dbtest.Seed(t, pool)
	_, err = p.DownTo(ctx, 79)
	require.NoError(t, err)
	var id string
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip)
		VALUES ($1, $2, $3, $4, $5, '10.0.0.1') RETURNING id`, f.OrgID, f.MemberID, f.ResourceID, f.GatewayID, f.InstanceID).Scan(&id))
	_, err = p.Up(ctx)
	require.NoError(t, err)
	var kind string
	var up int64
	require.NoError(t, pool.QueryRow(ctx, "SELECT kind, bytes_up FROM session WHERE id = $1", id).Scan(&kind, &up))
	assert.Equal(t, "terminal", kind)
	assert.Zero(t, up)

	_, err = pool.Exec(ctx, "UPDATE session SET kind = 'bogus' WHERE id = $1", id)
	require.ErrorContains(t, err, "session_kind_check")
	_, err = pool.Exec(ctx, "UPDATE resource SET idle_timeout = '30 seconds' WHERE id = $1", f.ResourceID)
	require.Error(t, err)
	_, err = pool.Exec(ctx, "UPDATE resource SET idle_timeout = '10 minutes', max_duration = '8 hours' WHERE id = $1", f.ResourceID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE resource SET max_duration = '169 hours' WHERE id = $1", f.ResourceID)
	require.Error(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO resource_health (resource_id, gateway_instance_id, org_id, ok, checked_at) VALUES ($1, $2, $3, true, now())",
		f.ResourceID, f.InstanceID, f.OrgID)
	require.NoError(t, err)
	// A row naming another organization's resource breaks the composite FK.
	otherOrg := dbtest.Org(t, pool)
	otherRes := dbtest.Resource(t, pool, otherOrg, "other", nil)
	_, err = pool.Exec(ctx, "INSERT INTO resource_health (resource_id, gateway_instance_id, org_id, ok, checked_at) VALUES ($1, $2, $3, true, now())",
		otherRes, f.OtherInstanceID, f.OrgID)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "23503", pgErr.Code)
	assert.Equal(t, "resource_health_resource_id_org_id_fkey", pgErr.ConstraintName)

	_, err = p.DownTo(ctx, 79)
	require.NoError(t, err)
	_, err = p.Up(ctx)
	require.NoError(t, err)
}

func TestBindingPortsCheck(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	org := dbtest.Org(t, pool)
	res := dbtest.Resource(t, pool, org, "db", nil)
	const q = "INSERT INTO access_binding (org_id, subject_type, subject_id, created_by, resource_id, ports) VALUES ($1, 'user', $2, $2, $3, $4)"
	seventeen := make([]string, 17)
	for i := range seventeen {
		seventeen[i] = fmt.Sprintf(`"[%d,%d]"`, i+1, i+1)
	}
	for _, ok := range []string{`{}`, `{"[5432,5432]"}`, `{"[1,65535]"}`, "{" + strings.Join(seventeen[:16], ",") + "}"} {
		_, err := sys.Exec(ctx, q, org, uuid.New(), res, ok)
		require.NoError(t, err, ok)
	}
	for _, bad := range []string{`{empty}`, `{NULL}`, `{"[0,5)"}`, `{"[65535,65537)"}`, `{"(,5)"}`, "{" + strings.Join(seventeen, ",") + "}"} {
		_, err := sys.Exec(ctx, q, org, uuid.New(), res, bad)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, bad)
		assert.Equal(t, "23514", pgErr.Code, bad)
		assert.Equal(t, "access_binding_ports_check", pgErr.ConstraintName, bad)
	}
}
