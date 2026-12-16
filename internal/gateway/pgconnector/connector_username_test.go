package pgconnector

import (
	"net"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// TestPGUsesIssuedUsername: a session logs in as the username of its
// credential (an issued one); without one as the resource's username, an
// agent as its agent_username.
func TestPGUsesIssuedUsername(t *testing.T) {
	users := make(chan string, 8)
	f := newFakeDB(t, nil, func(b *pgproto3.Backend, _ net.Conn, sm *pgproto3.StartupMessage) {
		users <- sm.Parameters["user"]
		if fakeLogin(b) {
			fakeLoop(b, func(pgproto3.FrontendMessage) {})
		}
	})
	cfg := &postgresv1.Config{Host: "127.0.0.1", Port: f.port, Database: "main", Username: "app", AgentUsername: "agent", Sslmode: "disable"}
	issued := passwordSecret("dyn")
	issued.Username = "wb-alice-a1b2c3"
	for name, tc := range map[string]struct {
		secret gateway.Secret
		agent  bool
		want   string
	}{
		"issued":        {issued, false, "wb-alice-a1b2c3"},
		"resource":      {passwordSecret("pw"), false, "app"},
		"agent":         {passwordSecret("pw"), true, "agent"},
		"agent, issued": {issued, true, "wb-alice-a1b2c3"},
	} {
		var opts []func(*proxy)
		if tc.agent {
			h, _ := newHooks(agentLimits())
			opts = append(opts, withHooks(h))
		}
		p := serveProxy(t.Context(), t, testResource(t, cfg), tc.secret, opts...)
		conn := clientOf(t, p, "main", nil, nil)
		assert.Equal(t, tc.want, <-users, name)
		require.NoError(t, conn.Close(t.Context()))
	}
}

// TestPGAgentIssuedNoAgentUsername: an agent's session whose credential was
// issued logs in with its username even when the resource has no
// agent_username; with neither it is refused.
func TestPGAgentIssuedNoAgentUsername(t *testing.T) {
	users := make(chan string, 2)
	f := newFakeDB(t, nil, func(b *pgproto3.Backend, _ net.Conn, sm *pgproto3.StartupMessage) {
		users <- sm.Parameters["user"]
		if fakeLogin(b) {
			fakeLoop(b, func(pgproto3.FrontendMessage) {})
		}
	})
	cfg := &postgresv1.Config{Host: "127.0.0.1", Port: f.port, Database: "main", Username: "app", Sslmode: "disable"}
	issued := passwordSecret("dyn")
	issued.Username = "wb-agent-a1b2c3"
	h, _ := newHooks(agentLimits())
	p := serveProxy(t.Context(), t, testResource(t, cfg), issued, withHooks(h))
	conn := clientOf(t, p, "main", nil, nil)
	assert.Equal(t, "wb-agent-a1b2c3", <-users)
	require.NoError(t, conn.Close(t.Context()))

	_, _, err := login(t.Context(), &gateway.Session{Secret: passwordSecret("pw")}, cfg, nil, "main", agentLimits())
	require.ErrorIs(t, err, errNoAgentUsername, "neither an issued username nor agent_username")
}
