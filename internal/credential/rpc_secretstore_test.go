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
