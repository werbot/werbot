package mongoconnector

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// TestMongoUsesIssuedUsername: a session logs in as the username of its
// credential (an issued one); without one as the resource's username, an
// agent as its agent_username.
func TestMongoUsesIssuedUsername(t *testing.T) {
	issued := passwordSecret(marker)
	issued.Username = "wb-alice-a1b2c3"
	agent := gateway.SessionHooks{Limits: &agentLimits}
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
		db := startDB(t, mongotest.Options{Users: map[string]string{"app": marker, "agent": marker, "wb-alice-a1b2c3": marker}})
		g := listenGW(t, gwOpts{db: db, secret: &tc.secret, hooks: tc.hooks})
		g.conn(t)
		require.Eventually(t, func() bool { return len(db.Logins()) == 1 }, 5*time.Second, 5*time.Millisecond, name)
		require.Equal(t, tc.want, db.Logins()[0], name)
	}
}
