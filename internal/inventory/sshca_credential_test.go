package inventory_test

import (
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/inventory"
)

// TestSetCredentialSSHCARPC: SetCredential takes ssh_ca without a value at an
// ssh resource and refuses it at other types. The request rules let an empty
// value through and still cap the size; credential.Service refuses an empty
// value of every other kind and any value of ssh_ca (internal/credential,
// TestSetCredentialSSHCA).
func TestSetCredentialSSHCARPC(t *testing.T) {
	e := setup(t)
	creds := newFakeCreds()
	h := inventory.NewHandler(e.svc, creds, nil, nil, nil)
	res, err := h.CreateResource(e.ctx, createReq("web", sshCfg("h")))
	require.NoError(t, err)
	ssh := res.Msg.GetResource().GetId()
	pg := createPG(t, h, e, "pg")

	req := func(id, kind string, value []byte) *werbotv1.SetCredentialRequest {
		return &werbotv1.SetCredentialRequest{ResourceId: id, Kind: kind, Value: value}
	}
	require.NoError(t, protovalidate.Validate(req(ssh, "ssh_ca", nil)), "no value passes the request rules")
	require.NoError(t, protovalidate.Validate(req(ssh, "password", nil)), "the server, not the rules, refuses an empty password")
	assert.Error(t, protovalidate.Validate(req(ssh, "password", make([]byte, 65537))), "the size cap stays")

	_, err = h.SetCredential(e.ctx, connect.NewRequest(req(pg, "ssh_ca", nil)))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, `credential kind "ssh_ca" is not accepted by type "postgres"`)
	assert.Empty(t, creds.m)

	_, err = h.SetCredential(e.ctx, connect.NewRequest(req(ssh, "ssh_ca", nil)))
	require.NoError(t, err)
	assert.Equal(t, map[credKey]connector.CredentialKind{{uuid.MustParse(ssh), "primary"}: connector.CredentialSSHCA}, creds.m)
	got, err := h.GetResource(e.ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: ssh}))
	require.NoError(t, err)
	assert.Equal(t, "ssh_ca", got.Msg.GetResource().GetCredentialKind())
}
