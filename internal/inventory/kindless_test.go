package inventory_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"

	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	_ "github.com/werbot/werbot/internal/connector/gcp_console" // a type without kinds
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
)

const noGateway = "resource type gcp_console does not use a gateway"

func consoleCfg() *gcpconsolev1.Config {
	return &gcpconsolev1.Config{SpEntityId: "https://sp.example.test/metadata", AcsUrl: "https://sp.example.test/acs"}
}

func (e env) console(t *testing.T, name string) inventory.Resource {
	t.Helper()
	r, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: name, Type: "gcp_console", Config: consoleCfg()})
	require.NoError(t, err)
	assert.Nil(t, r.GatewayID, name)
	return r
}

// poolNames are the names of the resources in the snapshot of pool.
func (e env) poolNames(t *testing.T, pool uuid.UUID) []string {
	t.Helper()
	rs, err := e.svc.ResourcesForGateway(e.ctx, e.org, pool)
	require.NoError(t, err)
	var names []string
	for _, r := range rs {
		names = append(names, r.Name)
	}
	return names
}

func TestConsoleResourceWithoutGateway(t *testing.T) {
	e, _ := consoleSetup(t)
	pool := e.newPool(t, "edge")
	_, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: "gcp", Type: "gcp_console", Config: consoleCfg(), GatewayID: &pool.ID})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	require.ErrorContains(t, err, noGateway)
	assert.Zero(t, e.count(t, "SELECT count(*) FROM resource"), "nothing is saved")

	r := e.console(t, "gcp")
	_, err = e.svc.Update(e.ctx, e.org, inventory.UpdateInput{ID: r.ID, Name: "renamed", GatewayID: &pool.ID})
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	require.ErrorContains(t, err, noGateway)
	got, err := e.svc.Get(e.ctx, e.org, r.ID)
	require.NoError(t, err)
	assert.Equal(t, "gcp", got.Name, "nothing is changed")
	assert.Nil(t, got.GatewayID)
}

// Create, Update and the first pool of the organization give a resource of a
// type without kinds no pool, whatever the number of pools; an ssh resource
// beside it gets one each time.
func TestKindlessResourceNeverPooled(t *testing.T) {
	e, _ := consoleSetup(t)
	update := func(r inventory.Resource) inventory.Resource {
		t.Helper()
		got, err := e.svc.Update(e.ctx, e.org, inventory.UpdateInput{ID: r.ID, Name: r.Name, Config: consoleCfg()})
		require.NoError(t, err)
		return got
	}
	early, server := e.console(t, "early"), e.create(t, "server", nil)
	assert.Nil(t, update(early).GatewayID, "no pool")

	first := e.newPool(t, "first")
	got, err := e.svc.Get(e.ctx, e.org, server.ID)
	require.NoError(t, err)
	assert.Equal(t, &first.ID, got.GatewayID, "the first pool takes the ssh resource")
	got, err = e.svc.Get(e.ctx, e.org, early.ID)
	require.NoError(t, err)
	assert.Nil(t, got.GatewayID, "the first pool leaves the console")

	one := e.console(t, "one")
	assert.Nil(t, update(one).GatewayID, "the only pool")
	assert.Equal(t, []string{"server"}, e.poolNames(t, first.ID))

	second := e.newPool(t, "second")
	several := e.console(t, "several")
	assert.Nil(t, update(several).GatewayID, "several pools, none asked for")
	assert.Equal(t, []string{"server"}, e.poolNames(t, first.ID))
	assert.Empty(t, e.poolNames(t, second.ID))
	_, owned, err := e.svc.OwnedBy(e.ctx, e.org, first.ID, several.ID)
	require.NoError(t, err)
	assert.False(t, owned)
}

// The three lists show a resource and a type without kinds: no kinds, no
// pool, health unknown.
func TestKindlessResourceListed(t *testing.T) {
	e, _ := consoleSetup(t)
	e.newPool(t, "edge")
	r := e.console(t, "gcp")
	h := inventory.NewHandler(e.svc, newFakeCreds(), fakeAccess{[]uuid.UUID{r.ID}}, e.gw, &fakeRequestable{})

	types, err := h.ListResourceTypes(e.ctx, connect.NewRequest(&werbotv1.ListResourceTypesRequest{}))
	require.NoError(t, err)
	var typ *werbotv1.ResourceType
	for _, ty := range types.Msg.GetTypes() {
		if ty.GetName() == "gcp_console" {
			typ = ty
		}
	}
	require.NotNil(t, typ)
	assert.Empty(t, typ.GetKinds())
	assert.Empty(t, typ.GetCredentialKinds())
	assert.Equal(t, "clouds", typ.GetCategory())

	list, err := h.ListResources(e.ctx, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetResources(), 1)
	res := list.Msg.GetResources()[0]
	assert.Equal(t, r.ID.String(), res.GetId())
	assert.Empty(t, res.GetGatewayId())
	assert.Equal(t, werbotv1.ResourceHealth_STATE_UNKNOWN, res.GetHealth().GetState())

	acc, err := h.ListAccessibleResources(e.ctx, connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
	require.NoError(t, err)
	require.Len(t, acc.Msg.GetResources(), 1)
	a := acc.Msg.GetResources()[0]
	assert.Equal(t, "gcp_console", a.GetType())
	assert.True(t, a.GetAllowed())
	assert.Empty(t, a.GetKinds())
	assert.Empty(t, a.GetSshAddress()+a.GetWsUrl()+a.GetHostKey(), "no gateway")
}

// The API answers the refusal of a pool as InvalidArgument.
func TestKindlessResourcePoolRPC(t *testing.T) {
	e, _ := consoleSetup(t)
	pool := e.newPool(t, "edge")
	h := inventory.NewHandler(e.svc, newFakeCreds(), fakeAccess{}, e.gw, &fakeRequestable{})
	cfg, err := anypb.New(consoleCfg())
	require.NoError(t, err)
	create := func(ctx context.Context, gateway string) error {
		_, err := h.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
			Name: "gcp", Type: "gcp_console", GatewayId: gateway, Config: cfg}))
		return err
	}
	err = create(e.ctx, pool.ID.String())
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.ErrorContains(t, err, noGateway)
	require.NoError(t, create(e.ctx, ""))
}
