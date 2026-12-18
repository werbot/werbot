package app

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/migrations"
)

// notOwned counts the tables, sequences, views and routines of public whose
// owner is not werbot_owner.
const notOwned = `SELECT (SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relowner <> 'werbot_owner'::regrole)
	+ (SELECT count(*) FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND proowner <> 'werbot_owner'::regrole)`

// mayOwn is 1 when the login may SET ROLE werbot_owner.
const mayOwn = `SELECT pg_has_role('werbot_owner', 'SET')::int`

// phase4 is a database as phase 4 left it: the login owns every object of
// public (goose up to 00740 and the River schema as the login), with one
// organization, its owner, a resource, the owner's browser session (token)
// and a scheduled River job.
type phase4 struct {
	url, token      string
	org, owner, res uuid.UUID
	login           *pgxpool.Pool // the login itself, no role switch
}

// newPhase4 makes the login a CREATEROLE role with ADMIN on the roles but no
// membership yet, as their creator has, so bootstrap's EnsureRoles grants
// the membership itself.
func newPhase4(t *testing.T) phase4 {
	t.Helper()
	user, password := dbtest.Role(t, "CREATEROLE")
	dbName, url := dbtest.Database(t, user, password)
	other, _ := dbtest.Role(t, "")
	// Makes sure the cluster roles exist; RolesSQL also grants schema public of
	// this database, so EnsureRoles finds the schema grants done (its own grant
	// is covered by TestEnsureRolesSchemaGrantsWithoutCreateRole).
	dbtest.RolesIn(t, dbName, other)
	dbtest.Exec(t, "GRANT werbot_owner, werbot_app, werbot_system TO "+user+" WITH ADMIN TRUE, INHERIT FALSE, SET FALSE")

	login, err := pgxpool.New(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(login.Close)
	sqlDB := stdlib.OpenDBFromPool(login)
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)
	_, err = p.UpTo(t.Context(), 740)
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	require.NoError(t, jobs.Migrate(t.Context(), login))

	raw := make([]byte, 32)
	_, _ = rand.Read(raw) // never fails (crypto/rand)
	d := phase4{url: url, token: base64.RawURLEncoding.EncodeToString(raw), login: login}
	hash := sha256.Sum256([]byte(d.token))
	require.NoError(t, login.QueryRow(t.Context(), `WITH o AS (INSERT INTO organization (name) VALUES ('acme') RETURNING id),
		s AS (INSERT INTO org_setting (org_id) SELECT id FROM o),
		u AS (INSERT INTO users (email, login, name, password_hash) VALUES ('owner@example.test', 'owner', 'Owner', 'x') RETURNING id),
		m AS (INSERT INTO membership (org_id, user_id, role) SELECT o.id, u.id, 'owner' FROM o, u),
		k AS (INSERT INTO user_session (token_hash, user_id, org_id, expires_at) SELECT $1, u.id, o.id, now() + interval '1 day' FROM o, u),
		r AS (INSERT INTO resource (org_id, name, type, category, config) SELECT id, 'srv', 'ssh', 'servers', '{}' FROM o RETURNING id),
		j AS (INSERT INTO river_job (kind, args, state, scheduled_at) VALUES ('upgrade.probe', '{}', 'scheduled', now() + interval '1 day'))
		SELECT o.id, u.id, r.id FROM o, u, r`, hash[:]).Scan(&d.org, &d.owner, &d.res))
	return d
}

// TestUpgradeTransfersOwnershipAndEnablesRLS: the first start of the server
// on a phase-4 database gives werbot_owner every object of public and turns
// row-level security on; the owner's session still works, the organization
// sees its rows and the River queue, a pool without context sees none.
func TestUpgradeTransfersOwnershipAndEnablesRLS(t *testing.T) {
	d := newPhase4(t)
	require.Positive(t, one(t, d.login, notOwned), "control: the login owns the schema")
	require.Zero(t, one(t, d.login, mayOwn), "control: no membership yet")

	httpAddr := freeAddr(t)
	r := startRun(t, []string{"server"}, env(map[string]string{
		"WERBOT_DATABASE_URL": d.url, "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": "http://" + httpAddr,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(),
		"WERBOT_ENV": "development",
	})).healthy(t)

	assert.Zero(t, one(t, d.login, notOwned), "every object of public belongs to werbot_owner")
	assert.Equal(t, 1, one(t, d.login, mayOwn), "EnsureRoles gave the login its membership")
	req := connect.NewRequest(&werbotv1.GetSessionRequest{})
	req.Header().Set("Cookie", "werbot_session="+d.token)
	me, err := werbotv1connect.NewAuthServiceClient(http.DefaultClient, r.api).GetSession(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, d.owner.String(), me.Msg.GetUser().GetId())

	app, err := db.Open(t.Context(), d.url)
	require.NoError(t, err)
	t.Cleanup(app.Close)
	var res, queued int
	require.NoError(t, dbx.InOrg(t.Context(), app, d.org, d.owner, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM resource WHERE id = $1),
			(SELECT count(*) FROM river_job WHERE kind = 'upgrade.probe')`, d.res).Scan(&res, &queued)
	}))
	assert.Equal(t, [2]int{1, 1}, [2]int{res, queued}, "the organization's resource and the queued job")
	assert.Zero(t, one(t, app, "SELECT count(*) FROM resource"), "no organization context: no rows")
}

func one(t *testing.T, pool *pgxpool.Pool, sql string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(t.Context(), sql).Scan(&n))
	return n
}
