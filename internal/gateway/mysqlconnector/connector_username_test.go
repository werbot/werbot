package mysqlconnector

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// TestMySQLUsesIssuedUsername: a session logs in as the username of its
// credential (an issued one); without one as the resource's username, an
// agent as its agent_username.
func TestMySQLUsesIssuedUsername(t *testing.T) {
	issued := passwordSecret(marker)
	issued.Username = "wb-alice-a1b2c3"
	agent := gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxRows: 10, MaxResultBytes: 1 << 20, MaxQueries: 10, StatementTimeout: time.Second}}
	for name, tc := range map[string]struct {
		secret gateway.Secret
		hooks  gateway.SessionHooks
		want   string
	}{
		"issued":        {issued, gateway.SessionHooks{}, "wb-alice-a1b2c3"},
		"resource":      {passwordSecret(marker), gateway.SessionHooks{}, "app"},
		"agent":         {passwordSecret(marker), agent, "agent"},
		"agent, issued": {issued, agent, "wb-alice-a1b2c3"},
	} {
		db := startDB(t, mysqltest.Options{})
		cfg := configOf(t, db)
		cfg.AgentUsername = "agent"
		_, _ = listenGW(t, cfg, tc.secret, tc.hooks).connect(t)
		logins := db.Logins()
		require.NotEmpty(t, logins, name)
		assert.Equal(t, tc.want, logins[0].User, name)
	}
}

// TestMySQLAgentIssuedNoAgentUsername: an agent's session whose credential
// was issued logs in with its username even when the resource has no
// agent_username; with neither it is refused.
func TestMySQLAgentIssuedNoAgentUsername(t *testing.T) {
	issued := passwordSecret(marker)
	issued.Username = "wb-agent-a1b2c3"
	agent := gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxRows: 10, MaxResultBytes: 1 << 20, MaxQueries: 10, StatementTimeout: time.Second}}
	db := startDB(t, mysqltest.Options{})
	cfg := configOf(t, db)
	cfg.AgentUsername = ""
	_, _ = listenGW(t, cfg, issued, agent).connect(t)
	logins := db.Logins()
	require.NotEmpty(t, logins)
	assert.Equal(t, "wb-agent-a1b2c3", logins[0].User)

	db = startDB(t, mysqltest.Options{})
	cfg = configOf(t, db)
	cfg.AgentUsername = ""
	_, _ = listenGW(t, cfg, passwordSecret(marker), agent).connect(t)
	require.Empty(t, db.Logins(), "neither an issued username nor agent_username: no login")
}
