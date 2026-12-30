package identity

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

const testPassword = "correct horse battery"

// testPasswordHash is computed once: argon2id is deliberately slow.
var testPasswordHash = sync.OnceValue(func() string {
	h, err := hashPassword(context.Background(), testPassword)
	if err != nil {
		panic(err)
	}
	return h
})

// testKeys is the installation's box and the organization keys on app, as the
// server builds them.
func testKeys(t testing.TB, app *pgxpool.Pool) (*secretbox.Box, *orgkey.Keys) {
	t.Helper()
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	require.NoError(t, err)
	keys, err := orgkey.New(context.Background(), app, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	return box, keys
}

func newTestService(t *testing.T) (*Service, *pgxpool.Pool, *dbtest.Mails) {
	t.Helper()
	app, _ := dbtest.New(t)
	q := &dbtest.Mails{}
	box, keys := testKeys(t, app)
	cfg := Config{WebURL: "https://werbot.test", MailDelivery: true, SecureCookies: true, Box: box, Keys: keys, Metrics: metrics.NewRegistry()}
	svc := New(app, q, cfg)
	svc.SetDeprovisionDeps((&fakeDeps{}).deps())
	return svc, dbtest.SystemPool(t, app), q
}

// sysOf is the werbot_system pool of the database of svc: raw SQL of a test.
func sysOf(t testing.TB, svc *Service) *pgxpool.Pool {
	t.Helper()
	return dbtest.SystemPool(t, svc.pool)
}

func seedOrg(t *testing.T, pool *pgxpool.Pool, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(),
		"INSERT INTO organization (name) VALUES ($1) RETURNING id", name).Scan(&id))
	_, err := pool.Exec(context.Background(), "INSERT INTO org_setting (org_id) VALUES ($1)", id)
	require.NoError(t, err)
	return id
}

// seedUser creates <login>@example.com with testPassword and a membership in orgID.
func seedUser(t *testing.T, pool *pgxpool.Pool, orgID uuid.UUID, login, role string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(ctx,
		"INSERT INTO users (email, login, name, password_hash) VALUES ($1, $2, $2, $3) RETURNING id",
		login+"@example.com", login, testPasswordHash()).Scan(&id))
	_, err := pool.Exec(ctx, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, $3)", orgID, id, role)
	require.NoError(t, err)
	return id
}

// loginCtx logs login in and returns a context carrying its principal and the session token.
func loginCtx(t *testing.T, svc *Service, login string) (context.Context, string) {
	t.Helper()
	ctx := context.Background()
	res, err := svc.Login(ctx, login+"@example.com", testPassword, "test")
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(ctx, res.Token)
	require.NoError(t, err)
	return principal.With(ctx, p), res.Token
}
