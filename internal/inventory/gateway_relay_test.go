package inventory_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestRelayURL(t *testing.T) {
	id := uuid.MustParse("0a1b2c3d-0000-4000-8000-00000000abcd")
	for webURL, want := range map[string]string{
		"https://h":         "wss://h/v1/ssh/" + id.String(),
		"http://h:8080":     "ws://h:8080/v1/ssh/" + id.String(),
		"https://h/":        "wss://h/v1/ssh/" + id.String(),
		"HTTPS://H:443":     "wss://H:443/v1/ssh/" + id.String(),
		"https://h/app/":    "wss://h/app/v1/ssh/" + id.String(),
		"https://u:pw@h":    "wss://h/v1/ssh/" + id.String(),
		"https://h?":        "wss://h/v1/ssh/" + id.String(),
		"https://h/a?b=c#d": "wss://h/a/v1/ssh/" + id.String(),
		"https://h:8443///": "wss://h:8443/v1/ssh/" + id.String(),
		"":                  "",
		"ftp://h":           "",
		"h":                 "",
	} {
		assert.Equal(t, want, inventory.RelayURL(webURL, id), "%q", webURL)
	}
}

func relayURLOf(id string) string { return "wss://web.example/v1/ssh/" + id }

// A new pool has the relay on and says so in the answer of CreateGateway and in ListGateways.
func TestCreateGatewayRelayOn(t *testing.T) {
	e := gwRPCSetup(t)
	res, err := e.admin.CreateGateway(context.Background(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	created := res.Msg.GetGateway()
	assert.True(t, created.GetRelay())
	assert.Equal(t, relayURLOf(created.GetId()), created.GetRelayUrl())

	list, err := e.admin.ListGateways(context.Background(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetGateways(), 1)
	assert.True(t, list.Msg.GetGateways()[0].GetRelay())
	assert.Equal(t, created.GetRelayUrl(), list.Msg.GetGateways()[0].GetRelayUrl())
}

func TestUpdateGatewayRelay(t *testing.T) {
	e := gwRPCSetup(t)
	g := e.newPool(t, "edge")
	update := func(c werbotv1connect.GatewayServiceClient, relay *bool) (*werbotv1.Gateway, error) {
		res, err := c.UpdateGateway(context.Background(), connect.NewRequest(&werbotv1.UpdateGatewayRequest{
			Id: g.ID.String(), SshAddress: "gw.example.com:2222", WsUrl: "wss://gw.example.com/v1/ssh", Relay: relay}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetGateway(), nil
	}
	events := func(where string) int {
		return e.count(t, `SELECT count(*) FROM audit_event WHERE action = 'gateway.update' AND target_id = $1 AND `+where, g.ID.String())
	}
	off, on := false, true

	// the member is refused before anything changes
	_, err := update(e.member, &off)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.True(t, e.relayOf(t, g.ID))

	got, err := update(e.admin, &off)
	require.NoError(t, err)
	assert.False(t, got.GetRelay())
	assert.Empty(t, got.GetRelayUrl(), "no relay url while the relay is off")
	assert.Equal(t, "gw.example.com:2222", got.GetSshAddress())
	assert.Equal(t, "wss://gw.example.com/v1/ssh", got.GetWsUrl())
	assert.False(t, e.relayOf(t, g.ID))
	assert.Equal(t, 1, events(`data = '{"ssh_address": "gw.example.com:2222", "ws_url": "wss://gw.example.com/v1/ssh", "relay": false}'::jsonb`))

	// unset keeps the switch while it is off and leaves the key out of the audit event
	got, err = update(e.admin, nil)
	require.NoError(t, err)
	assert.False(t, got.GetRelay())
	assert.Empty(t, got.GetRelayUrl())
	assert.Equal(t, 1, events(`NOT data ? 'relay'`))

	got, err = update(e.admin, &on)
	require.NoError(t, err)
	assert.True(t, got.GetRelay())
	assert.Equal(t, relayURLOf(g.ID.String()), got.GetRelayUrl())
	assert.Equal(t, 1, events(`data->'relay' = 'true'::jsonb`))

	// unset keeps the switch while it is on
	got, err = update(e.admin, nil)
	require.NoError(t, err)
	assert.True(t, got.GetRelay())
	assert.Equal(t, relayURLOf(g.ID.String()), got.GetRelayUrl())
	assert.True(t, e.relayOf(t, g.ID))
	assert.Equal(t, 2, events(`NOT data ? 'relay'`))
	assert.Equal(t, 4, events(`true`), "one event per accepted call")

	otherCtx, _ := e.otherOrg(t)
	_, err = e.gw.Update(otherCtx, g.ID, "", "", &off)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "pool of another org")
	assert.True(t, e.relayOf(t, g.ID), "the foreign call changed nothing")
}

// Resources carry the relay url of their pool only while its relay is on.
func TestAccessibleResourceRelayURL(t *testing.T) {
	e := gwSetup(t)
	on, off := e.newPool(t, "on"), e.newPool(t, "off")
	_, err := e.gw.Update(e.ctx, on.ID, "gw.example.com:2222", "wss://gw.example.com/v1/ssh", nil)
	require.NoError(t, err)
	disable := false
	_, err = e.gw.Update(e.ctx, off.ID, "gw.example.com:2223", "", &disable)
	require.NoError(t, err)
	a, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "a-on", Type: "ssh", Config: sshCfg("h"), GatewayID: &on.ID})
	require.NoError(t, err)
	b, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "b-off", Type: "ssh", Config: sshCfg("h"), GatewayID: &off.ID})
	require.NoError(t, err)

	member := dbtest.User(t, e.pool, e.org, "member")
	mctx := principal.With(context.Background(), principal.Principal{UserID: member, OrgID: e.org, Role: "member"})
	h := inventory.NewHandler(e.svc, fakeCreds{}, fakeAccess{[]uuid.UUID{a.ID, b.ID}}, e.gw, &fakeRequestable{})
	res, err := h.ListAccessibleResources(mctx, connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
	require.NoError(t, err)
	type endpoints struct{ ssh, ws, relay string }
	got := map[string]endpoints{}
	for _, r := range res.Msg.GetResources() {
		got[r.GetName()] = endpoints{r.GetSshAddress(), r.GetWsUrl(), r.GetRelayUrl()}
	}
	assert.Equal(t, map[string]endpoints{
		"a-on":  {"gw.example.com:2222", "wss://gw.example.com/v1/ssh", relayURLOf(on.ID.String())},
		"b-off": {"gw.example.com:2223", "", ""},
	}, got)
}

// relayOf reads the stored relay column of a pool.
func (e gwEnv) relayOf(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var relay bool
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT relay FROM gateway WHERE id = $1", id).Scan(&relay))
	return relay
}
