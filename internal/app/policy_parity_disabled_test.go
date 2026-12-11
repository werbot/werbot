package app

import (
	"log/slog"
	"net/netip"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestPolicyParityDisabled: through the server's own wiring (the policy
// reads Identity.DisabledMembers), a disabled user and the agent the user
// sponsors are denied with member:disabled on the server and on the gateway
// alike, through a team binding; enabled again, both are allowed.
func TestPolicyParityDisabled(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, user := s.org(t, "owner")
	p := agentParity{parity: parity{s: s, org: org, user: user, gw: dbtest.Gateway(t, s.pool, org, "gw"),
		snaps: newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots}, agent: uuid.New(), run: uuid.New()}
	team := dbtest.Team(t, s.pool, org, user)
	srv, err := s.d.Inventory.Create(ctx, org, inventory.CreateInput{Name: "srv", Type: "ssh", GatewayID: &p.gw,
		Config: &sshv1.Config{Host: "db.internal", Login: "root"}})
	require.NoError(t, err)
	p.srv = srv.ID
	s.bind(ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "team", SubjectId: team.String(), ResourceId: p.srv.String()})

	decide := func(name string, allow bool) {
		ps, pol, teams := p.compiledWith(ctx, t, nil)
		for who, agent := range map[string]*uuid.UUID{"person": nil, "agent": &p.agent} {
			server, gw := p.decideAgent(t, ps, pol, teams, "ssh.exec", "ls", false, agent)
			requireSame(t, server, gw, name+" "+who)
			assert.Equal(t, allow, server.Allow, "%s %s: %v", name, who, server.Reasons)
			assert.Equal(t, !allow, slices.Contains(server.Reasons, "member:disabled"), "%s %s: %v", name, who, server.Reasons)
		}
		server, gw := p.decide(ctx, t, "srv", netip.MustParseAddr("10.1.2.3"), "", monday10, 0, uuid.Nil)
		assert.Equal(t, allow, server, name+" connect server")
		assert.Equal(t, allow, gw, name+" connect gateway")
	}
	decide("positive control", true)
	_, err = s.pool.Exec(ctx, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", user)
	require.NoError(t, err)
	decide("disabled", false)
	_, err = s.pool.Exec(ctx, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", user)
	require.NoError(t, err)
	decide("enabled again", true)
}
