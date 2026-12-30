package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestEmbeddedGatewayKeepsRefusedToken: a server that refuses the version of the
// gateway does not cost a new token at each retry, unlike an organization that
// stopped being active; a database that does not answer costs none either.
func TestEmbeddedGatewayKeepsRefusedToken(t *testing.T) {
	pool, _, gws := embeddedSetup(t)
	sys := dbtest.SystemPool(t, pool)
	logger := slog.New(slog.DiscardHandler)
	j := embeddedJoin{pool: pool, gws: gws, logger: logger}
	gcfg := gateway.Config{DataDir: t.TempDir()}
	refresh := func() string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		ok, err := j.refresh(ctx, &gcfg)
		require.NoError(t, err)
		require.True(t, ok)
		return gcfg.JoinToken
	}
	token, first := refresh(), gcfg.OrgID
	refused := connect.NewError(connect.CodeFailedPrecondition, errors.New("gateway version too old"))
	require.False(t, runEnded(t.Context(), &gcfg, refused, time.Second, logger))
	assert.Equal(t, token, refresh())
	noDatabase, err := pgxpool.New(t.Context(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, err)
	defer noDatabase.Close()
	j.pool = noDatabase
	assert.Equal(t, token, refresh(), "no database")
	j.pool = pool

	second := dbtest.Org(t, pool)
	setOrgState(t, sys, first, "suspended")
	assert.NotEqual(t, token, refresh())
	assert.Equal(t, second, gcfg.OrgID)
}
