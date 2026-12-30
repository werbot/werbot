package app

import (
	"context"
	"log/slog"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestModuleHostSealsWithOrgKey: the server hands modules its organization
// keys.
func TestModuleHostSealsWithOrgKey(t *testing.T) {
	pool, _ := dbtest.New(t)
	a := dbtest.Seed(t, pool).OrgID
	b := dbtest.NewTenant(t, pool, "b").ID
	var host sdk.Host
	mods := []sdk.Module{{Name: "orgkeywire", Init: func(_ context.Context, h sdk.Host) error { host = h; return nil }}}
	startServe(t, config.Config{HTTPAddr: freeAddr(t)}, pool, mods, fstest.MapFS{}, slog.New(slog.DiscardHandler))

	ct, keyID, err := host.SealOrg(t.Context(), a, []byte("secret"))
	require.NoError(t, err)
	assert.Contains(t, keyID, orgkey.KeyIDPrefix)
	got, err := host.OpenOrg(t.Context(), a, ct, keyID)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(got))
	_, err = host.OpenOrg(t.Context(), b, ct, keyID)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
}
