package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/inventory"
)

// TestCIMDMountedOnMainMux: the client metadata document is served on the
// main mux beside the authorization server, whose /oauth/ routes stay its
// own; the callback needs a subject; MCPUpstreamService refuses agent tokens.
func TestCIMDMountedOnMainMux(t *testing.T) {
	r := startAgentRig(t)
	res, err := http.Get(r.base + "/oauth/mcp-client")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.NewDecoder(res.Body).Decode(&doc))
	_ = res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, "public, max-age=3600", res.Header.Get("Cache-Control"))
	assert.Equal(t, testPublicURL+"/oauth/mcp-client", doc["client_id"])
	assert.Equal(t, []any{testPublicURL + "/api/mcp-upstream/callback"}, doc["redirect_uris"])

	res, err = http.Get(r.base + "/oauth/authorize")
	require.NoError(t, err)
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	assert.NotContains(t, string(body), `"client_name":"Werbot"`, "/oauth/authorize is the authorization server's")

	code, _ := get(t, r.base+"/api/mcp-upstream/callback?state=x&code=y")
	assert.Equal(t, http.StatusUnauthorized, code)

	ctx := context.Background()
	cl := werbotv1connect.NewMCPUpstreamServiceClient(http.DefaultClient, r.base)
	run := r.runToken(t, "claude")
	_, err = cl.Connect(ctx, withBearer(&werbotv1.ConnectRequest{ResourceId: uuid.NewString()}, run))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.ErrorContains(t, err, "not allowed for agent tokens")
	_, err = cl.ListConnections(ctx, withBearer(&werbotv1.ListConnectionsRequest{}, run))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	list, err := cl.ListConnections(ctx, withBearer(&werbotv1.ListConnectionsRequest{}, r.token))
	require.NoError(t, err, "a member's own token")
	assert.Empty(t, list.Msg.GetConnections())
}

func TestUpstreamOf(t *testing.T) {
	id := uuid.New()
	up, ok := upstreamOf(inventory.Resource{ID: id, Name: "jira", Type: "mcp", Config: &mcpv1.Config{Url: "https://jira.example/mcp",
		AuthMode: "oauth", OauthClientId: "werbot-app", OauthScopes: []string{"read"}}})
	require.True(t, ok)
	assert.Equal(t, credential.MCPUpstream{ID: id, Name: "jira", URL: "https://jira.example/mcp", AuthMode: "oauth",
		ClientID: "werbot-app", Scopes: []string{"read"}}, up)
	_, ok = upstreamOf(inventory.Resource{Type: "ssh", Config: &sshv1.Config{}})
	assert.False(t, ok)
	_, ok = upstreamOf(inventory.Resource{Type: "mcp"}) // type no longer registered
	assert.False(t, ok)
}
