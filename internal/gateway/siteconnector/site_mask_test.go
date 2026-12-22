package siteconnector

import (
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// The connector gives the proxy the secret fields of the resource's preset: an
// agent gets them masked, a person as the application sent them.
func TestSiteMaskJSONReachesProxy(t *testing.T) {
	const body = `{"root_password":"marker-field-41c7","id":1}`
	allow := &connectortest.PDP{Rule: func(gateway.AccessRequest) gateway.Decision { return gateway.Decision{Allow: true} }}
	ask := func(preset string, h gateway.SessionHooks) string {
		e := newEnv(t, func(c *sitev1.Config) { c.Preset = preset }, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		})
		h.PDP = allow
		w := serve(t, e, h, http.MethodGet, "/v1/servers")
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}
	agent := gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxQueries: 1, MaxResultBytes: 1024}}
	assert.True(t, ask("hetzner", gateway.SessionHooks{}) == body, "a person gets the original")
	assert.True(t, ask("grafana", agent) == body, "a preset without secret fields masks none")
	assert.Equal(t, `{"root_password":"[masked]","id":1}`, ask("hetzner", agent))
}
