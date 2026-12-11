package inventory_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// SetAdmin stores the admin slot as Set or SetRef do, with its username; an
// empty one is refused with the text of credential.SetAdmin.
func (f fakeCreds) SetAdmin(ctx context.Context, org, id uuid.UUID, username string, k connector.CredentialKind, value []byte, ref string) error {
	if username == "" {
		return fmt.Errorf("%w: admin credential requires a username", apperr.ErrInvalidArgument)
	}
	f.users[id] = username
	if ref != "" {
		return f.SetRef(ctx, org, id, "admin", k, ref)
	}
	return f.Set(ctx, org, id, "admin", k, value)
}

// Admins returns the admin kinds and usernames of ids.
func (f fakeCreds) Admins(ctx context.Context, org uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]connector.CredentialKind, map[uuid.UUID]string, error) {
	kinds, _ := f.Kinds(ctx, org, ids, "admin")
	names := map[uuid.UUID]string{}
	for id := range kinds {
		names[id] = f.users[id]
	}
	return kinds, names, nil
}

// TestSetCredentialSlotAdminRPC: the admin slot needs a username and only
// it takes one (credential.SetAdmin checks the kind against the type:
// TestSetAdminCredentialRefuses); a member sets nothing; a value or a
// ref goes to SetAdmin with the username; GetResource and ListResources show
// the admin kind, username and ref, never the value; Clear empties them.
func TestSetCredentialSlotAdminRPC(t *testing.T) {
	e := setup(t)
	creds := newFakeCreds()
	h := inventory.NewHandler(e.svc, creds, nil, nil, nil)
	c := refClient(t, h, e, "owner")
	ctx := context.Background()
	pg := createPG(t, h, e, "pg")
	const marker = "pw-marker-admin-rpc"
	set := func(slot, username, kind string, value []byte, ref string) error {
		_, err := c.SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{
			ResourceId: pg, Slot: slot, Username: username, Kind: kind, Value: value, Ref: ref}))
		return err
	}
	invalid := func(err error, msg string) {
		t.Helper()
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), msg)
		assert.ErrorContains(t, err, msg)
	}
	invalid(set("admin", "", "password", []byte(marker), ""), "admin credential requires a username")
	invalid(set("", "wb_admin", "password", []byte(marker), ""), "username is only for the admin slot")
	invalid(set("agent_readonly", "wb_admin", "password", []byte(marker), ""), "username is only for the admin slot")
	err := set("admin", strings.Repeat("a", 129), "password", []byte(marker), "")
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "the request rule bounds the username")
	_, err = refClient(t, h, e, "member").SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: pg, Slot: "admin", Username: "wb_admin", Kind: "password", Value: []byte(marker)}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.Empty(t, creds.m, "a refused request stores nothing")

	require.NoError(t, set("admin", "wb_admin", "password", []byte(marker), ""))
	pgID := uuid.MustParse(pg)
	assert.Equal(t, map[credKey]connector.CredentialKind{{pgID, "admin"}: connector.CredentialPassword}, creds.m, "only the admin slot")
	get, err := c.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: pg}))
	require.NoError(t, err)
	r := get.Msg.GetResource()
	assert.Equal(t, "password", r.GetAdminCredentialKind())
	assert.Equal(t, "wb_admin", r.GetAdminUsername())
	assert.Empty(t, r.GetAdminCredentialRef())
	assert.Empty(t, r.GetCredentialKind(), "primary stays empty")
	js, err := protojson.Marshal(get.Msg)
	require.NoError(t, err)
	assert.NotContains(t, string(js), marker)

	require.NoError(t, set("admin", "wb_ref", "password", nil, appRef))
	list, err := c.ListResources(ctx, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetResources(), 1)
	r = list.Msg.GetResources()[0]
	assert.Equal(t, []string{"password", "wb_ref", appRef}, []string{r.GetAdminCredentialKind(), r.GetAdminUsername(), r.GetAdminCredentialRef()})

	_, err = c.ClearCredential(ctx, connect.NewRequest(&werbotv1.ClearCredentialRequest{ResourceId: pg, Slot: "admin"}))
	require.NoError(t, err)
	get, err = c.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: pg}))
	require.NoError(t, err)
	r = get.Msg.GetResource()
	assert.Equal(t, []string{"", "", ""}, []string{r.GetAdminCredentialKind(), r.GetAdminUsername(), r.GetAdminCredentialRef()})
}
