package siteconnector

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

// The sessions of a resource share the budget of its preset, on the resource's
// id; a preset without one, and no preset, have no budget.
func TestSiteBudgetReachesProxy(t *testing.T) {
	allow := &connectortest.PDP{Rule: func(gateway.AccessRequest) gateway.Decision { return gateway.Decision{Allow: true} }}
	for preset, limited := range map[string]bool{"digitalocean": true, "hetzner": true, "grafana": false, "": false} {
		e := newEnv(t, func(c *sitev1.Config) { c.Preset = preset }, nil)
		person := gateway.SessionHooks{PDP: allow}
		assert.Equal(t, http.StatusOK, serve(t, e, person, http.MethodGet, "/v1/x").Code, "positive control")
		for _, b := range []httpproxy.Budget{{PerHour: 5000, PerMinute: 250}, {PerHour: 3600}} {
			l, now := httpproxy.SharedLimiter(e.s.Resource.ID, b), time.Now().Add(time.Minute) // ahead of the requests: nothing comes back meanwhile
			for ok := true; ok; {
				ok, _ = l.Allow(now)
			}
		}
		want := http.StatusOK
		if limited {
			want = http.StatusTooManyRequests
		}
		for _, h := range []gateway.SessionHooks{person, {PDP: allow, Limits: &gateway.AgentLimits{MaxQueries: 1, MaxResultBytes: 1024}}} {
			assert.Equal(t, want, serve(t, e, h, http.MethodGet, "/v1/x").Code, preset)
		}
		other := newEnv(t, func(c *sitev1.Config) { c.Preset = preset }, nil)
		require.Equal(t, http.StatusOK, serve(t, other, person, http.MethodGet, "/v1/x").Code, "another resource has its own budget")
	}
}
