package credential_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/principal"
)

// rpcClient serves MCPUpstreamService of e as p (nil: no subject).
func rpcClient(t *testing.T, e *upEnv, p *principal.Principal) werbotv1connect.MCPUpstreamServiceClient {
	t.Helper()
	path, h := werbotv1connect.NewMCPUpstreamServiceHandler(credential.NewMCPUpstreamHandler(e.up))
	mux := http.NewServeMux()
	mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p != nil {
			r = r.WithContext(principal.With(r.Context(), *p))
		}
		h.ServeHTTP(w, r)
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return werbotv1connect.NewMCPUpstreamServiceClient(srv.Client(), srv.URL)
}

func TestMCPUpstreamRPC(t *testing.T) {
	e := upSetup(t)
	e.as.Set(func(c *mcptest.AuthConfig) { c.CIMD = true })
	ctx := context.Background()

	anon := rpcClient(t, e, nil)
	_, err := anon.ListConnections(ctx, connect.NewRequest(&werbotv1.ListConnectionsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = anon.Connect(ctx, connect.NewRequest(&werbotv1.ConnectRequest{ResourceId: e.jira.String()}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	c := rpcClient(t, e, &e.user)
	_, err = c.Connect(ctx, connect.NewRequest(&werbotv1.ConnectRequest{ResourceId: "x"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	res, err := c.Connect(ctx, connect.NewRequest(&werbotv1.ConnectRequest{ResourceId: e.jira.String()}))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(res.Msg.GetAuthorizeUrl(), e.as.URL+"/authorize?"))

	r := e.res[e.jira]
	r.AuthMode = "none"
	e.res[e.jira] = r
	_, err = c.Connect(ctx, connect.NewRequest(&werbotv1.ConnectRequest{ResourceId: e.jira.String()}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	r.AuthMode = "oauth"
	e.res[e.jira] = r

	w := e.callback(&e.user, e.authorize(t, res.Msg.GetAuthorizeUrl()))
	require.Equal(t, http.StatusSeeOther, w.Code)
	list, err := c.ListConnections(ctx, connect.NewRequest(&werbotv1.ListConnectionsRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetConnections(), 1)
	got := list.Msg.GetConnections()[0]
	assert.Equal(t, e.jira.String(), got.GetResourceId())
	assert.Equal(t, "jira", got.GetResourceName())
	assert.True(t, got.GetConnected())
	assert.NotNil(t, got.GetExpiresAt())
	assert.Equal(t, []string{"read", "write"}, got.GetScopes())

	_, err = c.Disconnect(ctx, connect.NewRequest(&werbotv1.DisconnectRequest{ResourceId: e.jira.String()}))
	require.NoError(t, err)
	list, err = c.ListConnections(ctx, connect.NewRequest(&werbotv1.ListConnectionsRequest{}))
	require.NoError(t, err)
	assert.False(t, list.Msg.GetConnections()[0].GetConnected())
	assert.Nil(t, list.Msg.GetConnections()[0].GetExpiresAt())
}
