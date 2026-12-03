package redisconnector

import (
	"testing"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// TestReadonlyIntegration checks the stand's Redis 8 accounts (WERBOT_TEST_REDIS,
// deploy/e2e/databases/README.md) with the primary account app: agent
// (-@all +@read +ping) is ok, app (+@all) in the agent_readonly slot is
// has_write.
func TestReadonlyIntegration(t *testing.T) {
	addr := standAddr(t, "WERBOT_TEST_REDIS")
	pw := gateway.Secret{Kind: "password", Value: []byte(standPassword)}
	for agent, want := range map[string]string{"agent": gateway.ReadonlyOK, "app": gateway.ReadonlyHasWrite} {
		r := gateway.Resource{Name: "stand", Type: "redis", Config: configOf(t, addr, func(c *redisv1.Config) { c.AgentUsername = agent })}
		status, detail := Connector{}.CheckReadonly(t.Context(), r, pw, pw, tcpDial)
		if status != want {
			t.Errorf("%s: got %s %q, want %s", agent, status, detail, want)
		}
	}
}
