package inventory_test

import (
	"encoding/pem"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	_ "github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestSupportHidesAddresses: in ListResources and GetResource support reads the scheme,
// host and port of an MCP server, no audience and only the certificates, in config and
// in config_json. An admin of the customer reads all of it.
func TestSupportHidesAddresses(t *testing.T) {
	h, e := newHandler(t)
	b := dbtest.Org(t, e.pool)
	dbtest.Resource(t, e.pool, b, "of-b", nil)
	dbtest.Unchanged(t, e.pool, b)
	const secret = "https://u:p@h.example.test:8443/p?token=x#f" //nolint:gosec // an invented address
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}))
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")}))
	stored := &mcpv1.Config{Url: secret, AuthMode: "assertion", AssertionAudience: secret, CaPem: cert + key, OauthClientId: "client"}
	raw, err := protojson.Marshal(stored)
	require.NoError(t, err)
	// Not through the service, which refuses a login: an earlier version may have stored one.
	id := dbtest.Resource(t, e.pool, e.org, "mcp", nil)
	_, err = dbtest.SystemPool(t, e.pool).Exec(t.Context(), "UPDATE resource SET type = 'mcp', category = 'applications', config = $2 WHERE id = $1", id, raw)
	require.NoError(t, err)

	admin, _ := principal.From(e.ctx)
	support := admin
	support.SupportRequestID = new(uuid.New())
	for name, c := range map[string]struct {
		p    principal.Principal
		want *mcpv1.Config
	}{
		"admin":   {admin, stored},
		"support": {support, &mcpv1.Config{Url: "https://h.example.test:8443", AuthMode: "assertion", CaPem: cert, OauthClientId: "client"}},
	} {
		ctx := principal.With(e.ctx, c.p)
		list, err := h.ListResources(ctx, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
		require.NoError(t, err)
		one, err := h.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: id.String()}))
		require.NoError(t, err)
		i := slices.IndexFunc(list.Msg.GetResources(), func(r *werbotv1.Resource) bool { return r.GetId() == id.String() })
		require.GreaterOrEqual(t, i, 0)
		for _, r := range []*werbotv1.Resource{list.Msg.GetResources()[i], one.Msg.GetResource()} {
			var cfg, fromJSON mcpv1.Config
			require.NoError(t, r.GetConfig().UnmarshalTo(&cfg))
			require.NoError(t, protojson.Unmarshal([]byte(r.GetConfigJson()), &fromJSON))
			assert.True(t, proto.Equal(c.want, &cfg), "config as %s: %v", name, &cfg)
			assert.True(t, proto.Equal(c.want, &fromJSON), "config_json as %s: %s", name, r.GetConfigJson())
		}
	}
}
