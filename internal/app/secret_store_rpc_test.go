package app

import (
	"context"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// TestSecretStoreRPCAgentTokens: served, SecretStoreService answers the
// owner's browser session and CLI token; a run token is refused on every
// method and a call without a principal is Unauthenticated (Ruling C22).
func TestSecretStoreRPCAgentTokens(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	gw, err := werbotv1connect.NewGatewayServiceClient(r.web, r.base).CreateGateway(ctx,
		connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "gw"}))
	require.NoError(t, err)
	create := &werbotv1.CreateSecretStoreRequest{Name: "main", Address: "https://vault.example", AuthMethod: "jwt",
		AuthConfig: map[string]string{"role": "werbot"}, PoolIds: []string{gw.Msg.GetGateway().GetId()}}
	created, err := werbotv1connect.NewSecretStoreServiceClient(r.web, r.base).CreateSecretStore(ctx, connect.NewRequest(create))
	require.NoError(t, err, "the owner's browser session")
	id := created.Msg.GetStore().GetId()

	stores := werbotv1connect.NewSecretStoreServiceClient(http.DefaultClient, r.base)
	calls := map[string]func(token string) error{
		"ListSecretStores": func(tok string) error {
			_, err := stores.ListSecretStores(ctx, withBearer(&werbotv1.ListSecretStoresRequest{}, tok))
			return err
		},
		"CreateSecretStore": func(tok string) error {
			_, err := stores.CreateSecretStore(ctx, withBearer(create, tok))
			return err
		},
		"UpdateSecretStore": func(tok string) error {
			_, err := stores.UpdateSecretStore(ctx, withBearer(&werbotv1.UpdateSecretStoreRequest{Id: id, Address: create.GetAddress(),
				AuthMethod: "jwt", AuthConfig: create.GetAuthConfig(), PoolIds: create.GetPoolIds()}, tok))
			return err
		},
		"DeleteSecretStore": func(tok string) error {
			_, err := stores.DeleteSecretStore(ctx, withBearer(&werbotv1.DeleteSecretStoreRequest{Id: id}, tok))
			return err
		},
	}
	run := r.runToken(t, "claude")
	for name, call := range calls {
		assertDenied(t, call(run), "not allowed for agent tokens", name)
	}
	_, err = stores.ListSecretStores(ctx, connect.NewRequest(&werbotv1.ListSecretStoresRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "no principal")

	list, err := stores.ListSecretStores(ctx, withBearer(&werbotv1.ListSecretStoresRequest{}, r.token))
	require.NoError(t, err, "the owner's CLI token")
	require.Len(t, list.Msg.GetStores(), 1, "refused calls change nothing")
	_, err = stores.DeleteSecretStore(ctx, withBearer(&werbotv1.DeleteSecretStoreRequest{Id: id}, r.token))
	require.NoError(t, err)
}

// TestSetCredentialRefAPI: through the interceptors, the handler and the
// real credential service, a ref is stored and shown in GetResource; refs
// to an unknown store or of a server-side kind are refused; value and ref
// together are refused; both empty stays valid for ssh_ca only.
func TestSetCredentialRefAPI(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	gw, err := werbotv1connect.NewGatewayServiceClient(r.web, r.base).CreateGateway(ctx,
		connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "gw"}))
	require.NoError(t, err)
	pool := gw.Msg.GetGateway().GetId()
	_, err = werbotv1connect.NewSecretStoreServiceClient(r.web, r.base).CreateSecretStore(ctx, connect.NewRequest(
		&werbotv1.CreateSecretStoreRequest{Name: "main", Address: "https://vault.example", AuthMethod: "jwt",
			AuthConfig: map[string]string{"role": "werbot"}, PoolIds: []string{pool}}))
	require.NoError(t, err)
	res := werbotv1connect.NewResourceServiceClient(r.web, r.base)
	resource := func(name, typ, config string) string {
		created, err := res.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{Name: name, Type: typ,
			GatewayId: pool, ConfigJson: config}))
		require.NoError(t, err)
		return created.Msg.GetResource().GetId()
	}
	pg := resource("pg", "postgres", `{"host":"db","username":"app"}`)
	ssh := resource("web", "ssh", `{"host":"db.internal","login":"root"}`)
	set := func(m *werbotv1.SetCredentialRequest) error {
		_, err := res.SetCredential(ctx, connect.NewRequest(m))
		return err
	}
	refused := func(err error, code connect.Code, text string) {
		t.Helper()
		assert.Equal(t, code, connect.CodeOf(err), text)
		assert.ErrorContains(t, err, text)
	}

	refused(set(&werbotv1.SetCredentialRequest{ResourceId: pg, Kind: "password", Value: []byte("x"), Ref: "vault://main/secret/app#password"}),
		connect.CodeInvalidArgument, "value and ref are mutually exclusive")
	refused(set(&werbotv1.SetCredentialRequest{ResourceId: pg, Kind: "password"}), connect.CodeInvalidArgument, "credential value is empty")
	refused(set(&werbotv1.SetCredentialRequest{ResourceId: pg, Kind: "password", Ref: "vault://none/secret/app#password"}),
		connect.CodeFailedPrecondition, "secret store not found")
	refused(set(&werbotv1.SetCredentialRequest{ResourceId: ssh, Kind: "ssh_ca", Ref: "vault://main/secret/ca#key"}),
		connect.CodeInvalidArgument, `credential kind "ssh_ca" cannot be a reference`)
	require.NoError(t, set(&werbotv1.SetCredentialRequest{ResourceId: ssh, Kind: "ssh_ca"}))

	require.NoError(t, set(&werbotv1.SetCredentialRequest{ResourceId: pg, Kind: "password", Ref: "vault://main/secret/app#password"}))
	require.NoError(t, set(&werbotv1.SetCredentialRequest{ResourceId: pg, Slot: "agent_readonly", Kind: "password",
		Ref: "vault://main/secret/app-ro#password?version=2"}))
	get, err := res.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: pg}))
	require.NoError(t, err)
	got := get.Msg.GetResource()
	assert.Equal(t, "password", got.GetCredentialKind())
	assert.Equal(t, "vault://main/secret/app#password", got.GetCredentialRef())
	assert.Equal(t, "vault://main/secret/app-ro#password?version=2", got.GetAgentCredentialRef())
	assert.Equal(t, "pending", got.GetAgentReadonlyStatus())
}
