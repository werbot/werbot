package credential_test

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/principal"
)

// createReq is an approle store "main" offered to the pool of f.ResourceID.
func (e storeEnv) createReq() *werbotv1.CreateSecretStoreRequest {
	return &werbotv1.CreateSecretStoreRequest{Name: "main", Address: "https://vault.example:8200", AuthMethod: "approle",
		AuthSecret: authMarker, AuthConfig: map[string]string{"role_id": "r1"}, KvMounts: map[string]int32{"secret": 2},
		PoolIds: []string{e.f.GatewayID.String()}}
}

// storeCalls runs every SecretStoreService method of h in ctx; it returns
// the error per method.
func storeCalls(ctx context.Context, h *credential.SecretStoreHandler, create *werbotv1.CreateSecretStoreRequest, id string) map[string]error {
	_, list := h.ListSecretStores(ctx, connect.NewRequest(&werbotv1.ListSecretStoresRequest{}))
	_, created := h.CreateSecretStore(ctx, connect.NewRequest(create))
	_, updated := h.UpdateSecretStore(ctx, connect.NewRequest(&werbotv1.UpdateSecretStoreRequest{Id: id, Address: create.GetAddress(),
		AuthMethod: create.GetAuthMethod(), AuthConfig: create.GetAuthConfig(), PoolIds: create.GetPoolIds()}))
	_, deleted := h.DeleteSecretStore(ctx, connect.NewRequest(&werbotv1.DeleteSecretStoreRequest{Id: id}))
	return map[string]error{"List": list, "Create": created, "Update": updated, "Delete": deleted}
}

func TestSecretStoreRPC(t *testing.T) {
	e := storeSetup(t)
	h := credential.NewSecretStoreHandler(e.svc)
	stored, err := e.svc.CreateSecretStore(e.ctx, e.p, e.jwt("other"))
	require.NoError(t, err)

	member := principal.With(context.Background(), e.f.Principal(e.f.MemberID))
	for name, err := range storeCalls(member, h, e.createReq(), stored.ID.String()) {
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "member "+name)
	}
	for name, err := range storeCalls(context.Background(), h, e.createReq(), stored.ID.String()) {
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "no principal "+name)
	}
	list, err := e.svc.ListSecretStores(e.ctx, e.p)
	require.NoError(t, err)
	assert.Len(t, list, 1, "refused calls change nothing")

	created, err := h.CreateSecretStore(e.ctx, connect.NewRequest(e.createReq()))
	require.NoError(t, err)
	got := created.Msg.GetStore()
	assert.Equal(t, "main", got.GetName())
	assert.Equal(t, "vault", got.GetKind())
	assert.Equal(t, map[string]int32{"secret": 2}, got.GetKvMounts())
	assert.Equal(t, []string{e.f.GatewayID.String()}, got.GetPoolIds())

	admin := principal.With(context.Background(), e.f.Principal(e.f.AdminID))
	updated, err := h.UpdateSecretStore(admin, connect.NewRequest(&werbotv1.UpdateSecretStoreRequest{Id: got.GetId(),
		Address: got.GetAddress(), Namespace: "team-a", AuthMethod: "approle", AuthConfig: map[string]string{"role_id": "r2"},
		PoolIds: []string{e.f.GatewayID.String(), e.f.OtherGatewayID.String()}}))
	require.NoError(t, err, "an admin updates; an empty auth secret keeps the stored one")
	assert.Equal(t, "team-a", updated.Msg.GetStore().GetNamespace())
	assert.True(t, updated.Msg.GetStore().GetHasAuthSecret())

	listed, err := h.ListSecretStores(e.ctx, connect.NewRequest(&werbotv1.ListSecretStoresRequest{}))
	require.NoError(t, err)
	names := []string{}
	for _, s := range listed.Msg.GetStores() {
		names = append(names, s.GetName())
	}
	assert.Equal(t, []string{"main", "other"}, names)

	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, appRef))
	_, err = h.DeleteSecretStore(e.ctx, connect.NewRequest(&werbotv1.DeleteSecretStoreRequest{Id: got.GetId()}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.ErrorContains(t, err, "secret store is in use")
	_, err = h.DeleteSecretStore(e.ctx, connect.NewRequest(&werbotv1.DeleteSecretStoreRequest{Id: stored.ID.String()}))
	require.NoError(t, err)
	_, err = h.DeleteSecretStore(e.ctx, connect.NewRequest(&werbotv1.DeleteSecretStoreRequest{Id: stored.ID.String()}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "deleted")
}

// Ids and pool ids that are not UUIDs, and domain refusals, are InvalidArgument.
func TestSecretStoreRPCInvalid(t *testing.T) {
	e := storeSetup(t)
	h := credential.NewSecretStoreHandler(e.svc)
	for name, err := range storeCalls(e.ctx, h, &werbotv1.CreateSecretStoreRequest{Name: "Bad Name"}, "x") {
		if name != "List" {
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
		}
	}
	bad := e.createReq()
	bad.PoolIds = []string{"x"}
	_, err := h.CreateSecretStore(e.ctx, connect.NewRequest(bad))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "pool_ids must be UUIDs")
	_, err = h.UpdateSecretStore(e.ctx, connect.NewRequest(&werbotv1.UpdateSecretStoreRequest{Id: uuid.NewString(),
		Address: "https://vault.example", AuthMethod: "jwt", AuthConfig: map[string]string{"role": "w"}, PoolIds: []string{"x"}}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = h.CreateSecretStore(e.ctx, connect.NewRequest(e.createReq()))
	require.NoError(t, err)
	_, err = h.CreateSecretStore(e.ctx, connect.NewRequest(e.createReq()))
	assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err))
}

// Answers carry has_auth_secret, never the auth secret (preflight §7 #8).
func TestSecretStoreRPCNeverReturnsSecret(t *testing.T) {
	e := storeSetup(t)
	h := credential.NewSecretStoreHandler(e.svc)
	created, err := h.CreateSecretStore(e.ctx, connect.NewRequest(e.createReq()))
	require.NoError(t, err)
	listed, err := h.ListSecretStores(e.ctx, connect.NewRequest(&werbotv1.ListSecretStoresRequest{}))
	require.NoError(t, err)
	req := e.createReq()
	updated, err := h.UpdateSecretStore(e.ctx, connect.NewRequest(&werbotv1.UpdateSecretStoreRequest{Id: created.Msg.GetStore().GetId(),
		Address: req.GetAddress(), AuthMethod: req.GetAuthMethod(), AuthSecret: authMarker, AuthConfig: req.GetAuthConfig(),
		PoolIds: req.GetPoolIds()}))
	require.NoError(t, err)

	assert.True(t, created.Msg.GetStore().GetHasAuthSecret())
	assert.True(t, listed.Msg.GetStores()[0].GetHasAuthSecret())
	for _, m := range []proto.Message{created.Msg, listed.Msg, updated.Msg} {
		js, err := protojson.Marshal(m)
		require.NoError(t, err)
		if strings.Contains(string(js), authMarker) {
			t.Fatal("an answer carries the auth secret")
		}
	}
}

// TestSupportHidesAddresses: of the address of a store, and of one in its auth config,
// support reads the scheme, host and port, and of the PEM text the certificates. An owner of the customer reads all of it.
func TestSupportHidesAddresses(t *testing.T) {
	e := storeSetup(t)
	stored, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	const address, ca = "https://u:p@vault.example:8200/token?x=y#z", "-----BEGIN PRIVATE KEY-----\neA==\n-----END PRIVATE KEY-----\n" //nolint:gosec // invented values
	_, err = e.sys.Exec(e.ctx, "UPDATE secret_store SET address = $2, ca_pem = $3, auth_config = auth_config || jsonb_build_object('platform_url', $2::text, 'audience', 'team/app') WHERE id = $1",
		stored.ID, address, ca)
	require.NoError(t, err)
	support := e.p
	support.SupportRequestID = new(uuid.New())
	for name, c := range map[string]struct {
		p    principal.Principal
		want []string
	}{"owner": {e.p, []string{address, ca}}, "support": {support, []string{"https://vault.example:8200", ""}}} {
		res, err := credential.NewSecretStoreHandler(e.svc).ListSecretStores(principal.With(e.ctx, c.p), connect.NewRequest(&werbotv1.ListSecretStoresRequest{}))
		require.NoError(t, err)
		require.Len(t, res.Msg.GetStores(), 1)
		got := res.Msg.GetStores()[0]
		assert.Equal(t, c.want, []string{got.GetAddress(), got.GetCaPem()}, name)
		assert.Equal(t, map[string]string{"role_id": "r1", "audience": "team/app", "platform_url": c.want[0]}, got.GetAuthConfig(), name)
	}
}
