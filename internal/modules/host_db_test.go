package modules

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// dbHost initializes the module "t" on pool, logging to log (nil: none),
// and returns its Host.
func dbHost(t *testing.T, pool *pgxpool.Pool, log io.Writer) sdk.Host {
	t.Helper()
	var h sdk.Host
	cfg := Config{Pool: pool, Access: access.New(pool, nil, nil, access.Config{})}
	if log != nil {
		cfg.Logger = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	newTestHost(t, cfg, grants{}, sdk.Module{Name: "t", Init: func(_ context.Context, host sdk.Host) error { h = host; return nil }})
	return h
}

// txState is the role and the organization context of a transaction.
type txState struct{ role, org, user string }

func readTx(ctx context.Context, tx pgx.Tx) (s txState, err error) {
	err = tx.QueryRow(ctx, `SELECT current_user, coalesce(current_setting('werbot.org_id', true), ''),
		coalesce(current_setting('werbot.user_id', true), '')`).Scan(&s.role, &s.org, &s.user)
	return s, err
}

// TestHostInOrg: Host.InOrg runs as werbot_app in the orgID argument (never
// the principal's organization), as the principal's user or none; uuid.Nil
// is dbx.ErrNoOrg without a transaction; the organization sees its own rows
// and not another's.
func TestHostInOrg(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	h := dbHost(t, pool, nil)
	ctx := t.Context()
	inOrg := func(ctx context.Context, org uuid.UUID) (s txState, err error) {
		err = h.InOrg(ctx, org, func(tx pgx.Tx) (err error) { s, err = readTx(ctx, tx); return err })
		return s, err
	}

	got, err := inOrg(principal.With(ctx, principal.Principal{UserID: a.Member, OrgID: a.ID, Role: principal.RoleMember}), a.ID)
	require.NoError(t, err)
	assert.Equal(t, txState{"werbot_app", a.ID.String(), a.Member.String()}, got, "with a principal: its user")
	got, err = inOrg(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, txState{"werbot_app", a.ID.String(), ""}, got, "without a principal: no user")
	got, err = inOrg(principal.With(ctx, principal.Principal{UserID: a.Member, OrgID: a.ID, Role: principal.RoleMember}), b.ID)
	require.NoError(t, err)
	assert.Equal(t, txState{"werbot_app", b.ID.String(), a.Member.String()}, got, "the orgID argument, not the principal's organization")

	called := false
	err = h.InOrg(ctx, uuid.Nil, func(pgx.Tx) error { called = true; return nil })
	require.ErrorIs(t, err, dbx.ErrNoOrg)
	assert.False(t, called, "no transaction without an organization")

	var own, foreign int
	require.NoError(t, h.InOrg(ctx, a.ID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM resource WHERE id = $1", a.Resource).Scan(&own); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT count(*) FROM resource WHERE id = $1", b.Resource).Scan(&foreign)
	}))
	assert.Equal(t, 1, own, "positive control: the organization's own resource")
	assert.Zero(t, foreign, "another organization's resource is not visible")
}

// TestHostSystemReason: Host.System takes only module:<own name>:<reason>
// ([a-z_]{1,32}) and runs as werbot_system, counted under the module reason
// and logged with the full reason; any other reason is refused before a
// transaction.
func TestHostSystemReason(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	var log bytes.Buffer
	h := dbHost(t, pool, &log)
	reg := metrics.NewRegistry()
	dbx.Instrument(reg)
	ctx := t.Context()

	var got txState
	var n int
	require.NoError(t, h.System(ctx, "module:t:sweep", func(tx pgx.Tx) (err error) {
		if got, err = readTx(ctx, tx); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT count(*) FROM resource WHERE id = ANY($1)", []uuid.UUID{a.Resource, b.Resource}).Scan(&n)
	}))
	assert.Equal(t, txState{role: "werbot_system"}, got)
	assert.Equal(t, 2, n, "a system transaction sees every organization")
	assert.Equal(t, "1", moduleTxTotal(t, reg))
	assert.Contains(t, log.String(), `msg="db system tx" module=t reason=module:t:sweep`)

	for _, r := range []string{"module:other:x", "sweep", "module:t:", "module:t:Bad", "module:t:a:b", "module:t:" + strings.Repeat("a", 33),
		"module:tt:x", "module:t", "", " module:t:sweep"} {
		called := false
		err := h.System(ctx, r, func(pgx.Tx) error { called = true; return nil })
		require.EqualError(t, err, `sdk: invalid System reason "`+r+`"`)
		assert.False(t, called, "no transaction for %q", r)
	}
	assert.Equal(t, "1", moduleTxTotal(t, reg), "refused reasons open no transaction")
	require.NoError(t, h.System(ctx, "module:t:"+strings.Repeat("a", 32), func(pgx.Tx) error { return nil }), "32 characters pass")
}

// TestHostWithOrg: Host.Approvals().Get without a principal reads in the
// organization of Host.WithOrg: its own approval passes, another
// organization's is sdk.ErrNotFound, none is dbx.ErrNoOrg; a principal
// comes before WithOrg.
func TestHostWithOrg(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	h := dbHost(t, pool, nil)
	ctx := t.Context()
	ap := h.Approvals()

	got, err := ap.Get(h.WithOrg(ctx, a.ID), a.AccessRequest)
	require.NoError(t, err, "positive control: the organization's own approval")
	assert.Equal(t, a.ID, got.OrgID)
	_, err = ap.Get(h.WithOrg(ctx, b.ID), a.AccessRequest)
	require.ErrorIs(t, err, sdk.ErrNotFound, "another organization's approval")
	_, err = ap.RevokeGrants(h.WithOrg(ctx, b.ID), a.AccessRequest, "x", "itsm")
	require.ErrorIs(t, err, sdk.ErrNotFound, "another organization's approval")
	_, err = ap.Get(ctx, a.AccessRequest)
	require.ErrorIs(t, err, dbx.ErrNoOrg, "no principal and no WithOrg")

	asB := principal.With(ctx, principal.Principal{UserID: b.Owner, OrgID: b.ID, Role: principal.RoleOwner})
	_, err = ap.Get(h.WithOrg(asB, a.ID), a.AccessRequest)
	require.ErrorIs(t, err, sdk.ErrNotFound, "the principal's organization comes first")
	got, err = ap.Get(principal.With(ctx, principal.Principal{UserID: a.Owner, OrgID: a.ID, Role: principal.RoleOwner}), a.AccessRequest)
	require.NoError(t, err, "positive control: the principal's own approval")
	assert.Equal(t, a.AccessRequest, got.ID)
}

// TestHostDBEmptyContext: Host.DB runs as werbot_app without an
// organization and sees no row of any organization.
func TestHostDBEmptyContext(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	h := dbHost(t, pool, nil)
	ctx := t.Context()
	ids := []uuid.UUID{a.Resource, b.Resource}

	var all int
	require.NoError(t, dbtest.SystemPool(t, pool).QueryRow(ctx, "SELECT count(*) FROM resource WHERE id = ANY($1)", ids).Scan(&all))
	require.Equal(t, 2, all, "positive control: both organizations have a resource")
	var role string
	var n int
	db := h.DB() //nolint:staticcheck // the deprecated Host.DB is what this test pins
	require.NoError(t, db.QueryRow(ctx, "SELECT current_user, count(*) FROM resource").Scan(&role, &n))
	assert.Equal(t, "werbot_app", role)
	assert.Zero(t, n)
}

// moduleTxTotal is the value of werbot_db_system_tx_total{reason="module"} in reg.
func moduleTxTotal(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for line := range strings.Lines(rec.Body.String()) {
		if v, ok := strings.CutPrefix(line, `werbot_db_system_tx_total{reason="module"} `); ok {
			return strings.TrimSpace(v)
		}
	}
	t.Fatal("no werbot_db_system_tx_total{reason=\"module\"} sample")
	return ""
}
