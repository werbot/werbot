package policy

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/werbot/werbot/internal/connector/site/sitequery" // the dialect of site
)

// siteResource inserts a resource of the organization and lists it as a site
// of preset, bound to the owner.
func (e env) siteResource(t *testing.T, preset string, approval ...string) uuid.UUID {
	t.Helper()
	id := e.resource(t, e.org)
	r := &e.res[e.org][len(e.res[e.org])-1]
	r.Type, r.Preset, r.ApprovalClasses = "site", preset, approval
	e.bind(e.org, e.owner, id)
	return id
}

// TestCommand classes the request text of a site by the rules of its preset.
func TestTestCommandSite(t *testing.T) {
	e, a1 := agentSetup(t)
	sites := map[string]uuid.UUID{"": e.siteResource(t, ""), "grafana": e.siteResource(t, "grafana"),
		"digitalocean": e.siteResource(t, "digitalocean", "destructive"), "unknown": e.siteResource(t, "unknown")}
	for _, c := range []struct {
		preset, text, class string
		person, agent       bool
		obligations         []string
	}{
		{"", "GET /api/admin/settings", "read", true, true, nil},
		{"grafana", "GET /api/admin/settings", "admin", true, false, nil},
		{"grafana", "GET /api/dashboards/home", "read", true, true, nil},
		{"digitalocean", "GET /v2/droplets", "read", true, true, nil},
		{"digitalocean", "DELETE /v2/droplets/1", "destructive", false, false, []string{ObligationApproval}},
		{"unknown", "GET /", "opaque", true, false, nil},
	} {
		t.Run(c.preset+" "+c.text, func(t *testing.T) {
			got, err := e.svc.TestCommand(e.ctx, e.org, e.owner, sites[c.preset], c.text, "", ip10, time.Time{})
			require.NoError(t, err)
			assert.False(t, got.Transient)
			assert.Equal(t, []string{c.class}, got.Classes)
			assert.Equal(t, c.person, got.Allow, "%v", got.Reasons)
			assert.Equal(t, c.obligations, got.Obligations)
			got, err = e.svc.TestCommandAgent(e.ctx, e.org, a1, sites[c.preset], c.text, "", ip10, time.Time{})
			require.NoError(t, err)
			assert.Equal(t, c.agent, got.Allow, "%v", got.Reasons)
			assert.Empty(t, got.Obligations, "an approval never lifts the agent's refusal")
		})
	}
}

// A site is listed for an agent without an agent credential, for reads only.
func TestAgentResourcesSite(t *testing.T) {
	e, a1 := agentSetup(t)
	site := e.siteResource(t, "digitalocean", "destructive")
	got, err := e.svc.AgentResources(e.ctx, e.org, a1, ip10, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]ClassAccess{site: {Allowed: []string{"read"}}}, got)
}
