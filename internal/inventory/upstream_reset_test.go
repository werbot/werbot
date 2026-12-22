package inventory_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/inventory"
)

func oauthCfg() *mcpv1.Config {
	return &mcpv1.Config{Url: "https://jira.example/mcp", AuthMode: "oauth", OauthClientId: "werbot", OauthScopes: []string{"read"}}
}

// A new url, auth_mode or oauth_client_id of an oauth mcp resource deletes
// the members' upstream tokens in the same update: they were obtained from
// the old authorization server for the old client. Other changes keep them.
func TestUpdateMCPUpstreamDropsTokens(t *testing.T) {
	e := setup(t)
	for name, tc := range map[string]struct {
		edit func(c *mcpv1.Config)
		kept bool
	}{
		"url":             {edit: func(c *mcpv1.Config) { c.Url = "https://other.example/mcp" }},
		"auth_mode":       {edit: func(c *mcpv1.Config) { c.AuthMode, c.OauthClientId, c.OauthScopes = "none", "", nil }},
		"oauth_client_id": {edit: func(c *mcpv1.Config) { c.OauthClientId = "another" }},
		"oauth_scopes":    {edit: func(c *mcpv1.Config) { c.OauthScopes = []string{"read", "write"} }, kept: true},
		"same config":     {edit: func(*mcpv1.Config) {}, kept: true},
		"name only":       {kept: true},
	} {
		r, err := e.svc.Create(e.ctx, e.org, inventory.CreateInput{Name: strings.NewReplacer("_", "-", " ", "-").Replace(name), Type: "mcp", Config: oauthCfg()})
		require.NoError(t, err)
		_, err = e.pool.Exec(context.Background(), `INSERT INTO mcp_upstream_token
			(org_id, user_id, resource_id, client_id, issuer, access_ciphertext, key_id, expires_at)
			VALUES ($1, $2, $3, 'werbot', 'https://as.example', '\x00', 'k', now() + interval '1 hour')`, e.org, e.owner, r.ID)
		require.NoError(t, err)
		in := inventory.UpdateInput{ID: r.ID, Name: r.Name}
		if tc.edit != nil {
			cfg := oauthCfg()
			tc.edit(cfg)
			in.Config = cfg
		}
		_, err = e.svc.Update(e.ctx, e.org, in)
		require.NoError(t, err, name)
		var n int
		require.NoError(t, e.pool.QueryRow(context.Background(), "SELECT count(*) FROM mcp_upstream_token WHERE resource_id = $1", r.ID).Scan(&n))
		assert.Equal(t, tc.kept, n == 1, name)
	}
}
