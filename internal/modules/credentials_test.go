package modules

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// TestCredentialsInfoReplace: Host.Credentials answers for the resources of
// the caller's pool only, maps a missing one to sdk.ErrNotFound and, after
// a Replace commits, rebuilds the organization's snapshots.
func TestCredentialsInfoReplace(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	ctx := t.Context()
	box := newTestBox(t)
	keys, err := orgkey.New(ctx, pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	svc := credential.New(pool, box, keys)
	require.NoError(t, svc.Set(ctx, f.OrgID, f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, []byte("old-pw")))
	got := make(chan string, 4)
	ready := make(chan struct{}, 1)
	lctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = pgnotify.Listen(lctx, pool, map[string]func(string){pgnotify.OrgChanged: func(p string) { got <- p }},
			func() { ready <- struct{}{} }, func() {})
	}()
	t.Cleanup(func() { cancel(); <-done })
	<-ready
	creds := keepHost(t, Config{Pool: pool, Credentials: svc}, sdk.Module{Name: "t"}).Credentials()
	gw := sdk.GatewayCaller{OrgID: f.OrgID, PoolID: f.GatewayID, InstanceID: f.InstanceID}

	info, err := creds.Info(ctx, gw, f.ResourceID, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, "password", info.Kind)
	other := sdk.GatewayCaller{OrgID: f.OrgID, PoolID: f.OtherGatewayID, InstanceID: f.OtherInstanceID}
	_, err = creds.Info(ctx, other, f.ResourceID, credential.SlotPrimary)
	require.ErrorIs(t, err, sdk.ErrNotFound, "a resource of another pool")
	_, err = creds.Info(ctx, gw, f.ResourceID, credential.SlotAdmin)
	require.ErrorIs(t, err, sdk.ErrNotFound, "no credential in the slot")

	run := func(gw sdk.GatewayCaller, version int64) error {
		return dbx.InOrg(ctx, pool, gw.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			return creds.Replace(ctx, tx, gw, f.ResourceID, credential.SlotPrimary, []byte("new-pw"), version)
		})
	}
	require.ErrorIs(t, run(other, info.Version), sdk.ErrNotFound)
	require.ErrorIs(t, run(gw, info.Version+1), sdk.ErrCredentialChanged)
	require.NoError(t, run(gw, info.Version))
	select {
	case p := <-got:
		assert.Equal(t, f.OrgID.String(), p, "the snapshots of the organization are rebuilt")
	case <-time.After(time.Second):
		t.Fatal("no werbot_org_changed after Replace")
	}
	sec, err := svc.Reveal(ctx, f.OrgID, f.ResourceID, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, "new-pw", string(sec.Value))
}
