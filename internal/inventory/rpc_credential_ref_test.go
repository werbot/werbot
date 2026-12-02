package inventory_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/principal"
)

const appRef = "vault://main/secret/app#password"

// refClient serves h with the validate interceptor as role of e's
// organization (the owner's user id).
func refClient(t *testing.T, h *inventory.Handler, e env, role string) werbotv1connect.ResourceServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewResourceServiceHandler(h, connect.WithInterceptors(validate.NewInterceptor())))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(principal.With(r.Context(), principal.Principal{UserID: e.owner, OrgID: e.org, Role: role})))
	}))
	t.Cleanup(srv.Close)
	return werbotv1connect.NewResourceServiceClient(srv.Client(), srv.URL)
}

// TestSetCredentialRefRPC: a ref goes to SetRef in its slot after the
// slot and kind checks; value and ref together are refused by the request
// rule; both empty reaches the domain (ssh_ca); GetResource and
// ListResources show the refs; a member sets nothing.
func TestSetCredentialRefRPC(t *testing.T) {
	e := setup(t)
	creds := newFakeCreds()
	h := inventory.NewHandler(e.svc, creds, nil, nil, nil)
	c := refClient(t, h, e, "owner")
	ctx := context.Background()
	pg := createPG(t, h, e, "pg")
	sshRes, err := h.CreateResource(e.ctx, createReq("web", sshCfg("h")))
	require.NoError(t, err)
	ssh := sshRes.Msg.GetResource().GetId()
	set := func(c werbotv1connect.ResourceServiceClient, m *werbotv1.SetCredentialRequest) error {
		_, err := c.SetCredential(ctx, connect.NewRequest(m))
		return err
	}

	err = set(c, &werbotv1.SetCredentialRequest{ResourceId: pg, Kind: "password", Value: []byte("x"), Ref: appRef})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "value and ref are mutually exclusive")
	err = set(refClient(t, h, e, "member"), &werbotv1.SetCredentialRequest{ResourceId: pg, Kind: "password", Ref: appRef})
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	err = set(c, &werbotv1.SetCredentialRequest{ResourceId: pg, Slot: "agent_readonly", Kind: "private_key", Ref: appRef})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "the type's kinds hold for a ref")
	assert.Empty(t, creds.m, "a refused request stores nothing")

	require.NoError(t, set(c, &werbotv1.SetCredentialRequest{ResourceId: pg, Kind: "password", Ref: appRef}))
	agentRef := "vault://main/db/ro#cert"
	require.NoError(t, set(c, &werbotv1.SetCredentialRequest{ResourceId: pg, Slot: "agent_readonly", Kind: "client_cert", Ref: agentRef}))
	require.NoError(t, set(c, &werbotv1.SetCredentialRequest{ResourceId: ssh, Kind: "ssh_ca"}), "both empty reaches the domain")
	pgID := uuid.MustParse(pg)
	assert.Equal(t, map[credKey]string{{pgID, "primary"}: appRef, {pgID, "agent_readonly"}: agentRef}, creds.refs)
	assert.Equal(t, connector.CredentialSSHCA, creds.m[credKey{uuid.MustParse(ssh), "primary"}], "no ref: Set")

	get, err := c.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: pg}))
	require.NoError(t, err)
	r := get.Msg.GetResource()
	assert.Equal(t, "password", r.GetCredentialKind())
	assert.Equal(t, appRef, r.GetCredentialRef())
	assert.Equal(t, "client_cert", r.GetAgentCredentialKind())
	assert.Equal(t, agentRef, r.GetAgentCredentialRef())
	list, err := c.ListResources(ctx, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	for _, r := range list.Msg.GetResources() {
		assert.Equal(t, map[string]string{pg: appRef}[r.GetId()], r.GetCredentialRef(), r.GetName())
	}

	require.NoError(t, set(c, &werbotv1.SetCredentialRequest{ResourceId: pg, Kind: "password", Value: []byte("v")}))
	get, err = c.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: pg}))
	require.NoError(t, err)
	assert.Empty(t, get.Msg.GetResource().GetCredentialRef(), "a value replaces the ref")
}

// The ref field is bounded by the request rule.
func TestSetCredentialRefTooLong(t *testing.T) {
	e := setup(t)
	c := refClient(t, inventory.NewHandler(e.svc, newFakeCreds(), nil, nil, nil), e, "owner")
	ref := "vault://main/secret/" + strings.Repeat("a", 1100) + "#k"
	_, err := c.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: uuid.NewString(), Kind: "password", Ref: ref}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}
