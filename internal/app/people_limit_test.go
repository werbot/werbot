package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/sso"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

const peopleLimitText = "plan limit reached: active_humans"

// TestModuleProvisionLimit: a module of a running server that provisions a
// new person over the limit of A gets sdk.ErrLimitReached, and nothing is
// written; B is not held back.
func TestModuleProvisionLimit(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b, src := dbtest.Org(t, pool), dbtest.Org(t, pool), newPlanSource()
	src.set(a, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: 1}})
	src.set(b, sdk.Plan{})
	var host sdk.Host
	mod := sdk.Module{Name: "cloud", Init: func(_ context.Context, h sdk.Host) error {
		host = h
		h.AddOrgPlans(src)
		return nil
	}}
	startServe(t, config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true}, pool, []sdk.Module{mod}, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	provide := func(orgID uuid.UUID, email string) error {
		return host.System(t.Context(), "module:cloud:provision", func(tx pgx.Tx) error {
			_, _, err := host.Identity().Provision(t.Context(), tx, orgID, sdk.ProvisionInput{Email: email})
			return err
		})
	}
	require.NoError(t, provide(a, "ann@example.com"), "positive control: a place is left")
	err := provide(a, "abe@example.com")
	require.ErrorIs(t, err, sdk.ErrLimitReached)
	require.EqualError(t, err, peopleLimitText)
	require.NoError(t, provide(b, "ben@example.com"))
	require.NoError(t, provide(b, "bea@example.com"), "B has no limit")
	assert.Equal(t, 1, countRows(t, sys, "SELECT count(*) FROM membership WHERE org_id = $1", a))
	assert.Zero(t, countRows(t, sys, "SELECT count(*) FROM users WHERE email = 'abe@example.com'"))
}

// TestConnectorLoginLimit: the first login through a provider of A over the
// limit of A ends on the login page like any other failed one, and only the
// log has the reason; the form answers with the limit, but neither to a wrong
// password nor for a provider of B, whose plan lacks the function.
func TestConnectorLoginLimit(t *testing.T) {
	r := startHookRig(t)
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	h := sso.Handler(r.s.Identity, r.pool, r.s.OIDC)
	redirect := func(user string) (location string, cookies int) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/sso/orgidp/callback?idp="+r.conn.idps[r.a.OrgID].String()+"&user="+user, nil))
		return rec.Header().Get("Location"), len(rec.Header().Values("Set-Cookie"))
	}
	form := func(f dbtest.Fixture, user, password string) error {
		_, err := r.s.Identity.LoginExternal(t.Context(), r.conn.idps[f.OrgID], user, password, "ua")
		return err
	}
	location, cookies := redirect("ann")
	require.Equal(t, "/", location, "positive control: no limit")
	require.NotZero(t, cookies)
	require.NoError(t, form(r.a, "abe", "right"), "positive control: no limit")

	setOrgLimits(t, r.sys, 0, sdk.LimitActiveHumans)
	location, cookies = redirect("ada")
	assert.Equal(t, "/login?error=sso", location)
	assert.Zero(t, cookies)
	assert.Contains(t, logs.String(), `step=login err="`+peopleLimitText+`"`)
	require.EqualError(t, form(r.a, "ada", "right"), peopleLimitText)
	require.ErrorIs(t, form(r.a, "ada", "wrong"), apperr.ErrUnauthenticated)
	require.ErrorIs(t, form(r.b, "ada", "right"), apperr.ErrUnauthenticated)
	assert.Zero(t, countRows(t, r.sys, "SELECT count(*) FROM users WHERE email = 'ada@corp.example.test'"))

	location, _ = redirect("ann")
	require.Equal(t, "/", location, "a member")
	require.NoError(t, form(r.a, "abe", "right"), "a member")
}
