package app

import (
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/tunnel"
)

// supportPolicy is supportServices with a team of staff and the member of f that is bound to
// the ssh resource of f, a permit for everybody and one that names staff.
type supportPolicy struct {
	supportServices
	owner context.Context //nolint:containedctx // the caller of the test
	team  uuid.UUID
	snaps tunnel.Snapshots
}

func newSupportPolicy(t *testing.T) supportPolicy {
	t.Helper()
	s := supportPolicy{supportServices: newSupportServices(t)}
	s.snaps = newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots
	s.owner = principal.With(t.Context(), s.f.Principal(s.f.OwnerID))
	s.exec(t, "UPDATE resource SET gateway_id = $2, type = 'ssh' WHERE id = $1", s.f.ResourceID, s.f.GatewayID)
	s.team = dbtest.Team(t, s.pool, s.f.OrgID, s.staff, s.f.MemberID)
	s.bind(s.owner, t, &werbotv1.CreateBindingRequest{SubjectType: "team", SubjectId: s.team.String(), ResourceId: s.f.ResourceID.String()})
	for name, text := range map[string]string{
		"everybody": "permit (principal, action, resource);",
		"staff":     `permit (principal == Werbot::User::"` + s.staff.String() + `", action, resource);`,
	} {
		_, err := s.d.Policy.CreateCustomPolicy(s.owner, s.f.OrgID, policy.CustomPolicyInput{Name: name, Cedar: text, Enabled: true})
		require.NoError(t, err)
	}
	return s
}

// allows asks the server and the gateway, which has the snapshot of its pool, whether user
// may connect on port: both decide the same.
func (s supportPolicy) allows(t *testing.T, user uuid.UUID, port uint16) bool {
	t.Helper()
	p := parity{s: s.stage4, snaps: s.snaps, org: s.f.OrgID, user: user, gw: s.f.GatewayID}
	server, gw := p.decide(s.owner, t, "web", netip.MustParseAddr("10.1.2.3"), "", time.Now(), port, uuid.Nil)
	require.Equal(t, server, gw, "server and gateway")
	return server
}

// clause is how the policy leaves staff out.
func (s supportPolicy) clause() string {
	return `unless { [Werbot::User::"` + s.staff.String() + `"].contains(principal) }`
}

const joinTeam = "INSERT INTO team_member (org_id, team_id, user_id) VALUES ($1, $2, $3)"

// memberIDs are the members of snap.
func memberIDs(snap *gatewayv1.Snapshot) []string {
	var out []string
	for _, m := range snap.GetMembers() {
		out = append(out, m.GetUserId())
	}
	return out
}

// again ends the access of staff and starts the next one.
func (s *supportPolicy) again(t *testing.T) {
	t.Helper()
	dbtest.EndSupport(t, s.pool, s.request)
	s.request = dbtest.AskSupport(t, s.pool, s.request)
	s.grant(t)
}

// TestSupportPolicyInSnapshot: a gateway decides about support as the server does, by the
// text of the snapshot alone, so an old gateway does too. Its team and the permits for
// everybody and for this person open nothing; a binding to the person opens its port and
// a grant the resource. The next access of the person gets nothing of it. The snapshot of
// an organization without support has no word of this.
func TestSupportPolicyInSnapshot(t *testing.T) {
	s := newSupportPolicy(t)
	b := dbtest.NewFullTenant(t, s.pool, "b")
	dbtest.Unchanged(t, s.pool, b.ID)
	assert.True(t, s.allows(t, s.f.MemberID, 22), "a regular member")
	assert.False(t, s.allows(t, s.staff, 0))
	assert.False(t, s.allows(t, s.staff, 22))
	snap, err := s.snaps.Org(s.owner, s.f.OrgID)
	require.NoError(t, err)
	assert.Contains(t, memberIDs(snap), s.staff.String())
	assert.Contains(t, snap.GetCedarPolicies(), s.clause())

	s.bind(s.owner, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: s.staff.String(), ResourceId: s.f.ResourceID.String(),
		Ports: []*connectorv1.PortRange{{Port: 5432}}})
	assert.True(t, s.allows(t, s.staff, 5432))
	assert.False(t, s.allows(t, s.staff, 22), "a port that the binding does not name")
	s.f.Grant(t, s.pool, s.staff, s.f.ResourceID, time.Hour)
	assert.True(t, s.allows(t, s.staff, 22), "a grant")

	s.again(t)
	s.exec(t, joinTeam, s.f.OrgID, s.team, s.staff)
	assert.False(t, s.allows(t, s.staff, 5432), "the next access")
	assert.False(t, s.allows(t, s.staff, 22))
	assert.True(t, s.allows(t, s.f.MemberID, 22), "a regular member")

	dbtest.EndSupport(t, s.pool, s.request)
	for org, name := range map[uuid.UUID]string{b.ID: "an organization without support", s.f.OrgID: "after the access"} {
		snap, err := s.snaps.Org(s.owner, org)
		require.NoError(t, err)
		require.NotEmpty(t, snap.GetCedarPolicies())
		assert.NotContains(t, snap.GetCedarPolicies(), "unless { [Werbot::User::", name)
	}
}

// TestSupportRoleOpensNothing: neither role of support opens a resource of any type, and the
// role of a regular admin does not either; a binding of a member does.
func TestSupportRoleOpensNothing(t *testing.T) {
	s := newSupportServices(t)
	owner := principal.With(t.Context(), s.f.Principal(s.f.OwnerID))
	var ids []uuid.UUID
	for _, typ := range connector.Types() {
		id := dbtest.Resource(t, s.pool, s.f.OrgID, "of-type-"+strings.ReplaceAll(typ.Name, "_", "-"), nil)
		s.exec(t, `UPDATE resource SET type = $2::text, config = CASE $2::text WHEN 'echo' THEN '"x"'::jsonb WHEN 'site' THEN '{"upstream": "https://app.example.test"}' ELSE config END WHERE id = $1`, id, typ.Name)
		s.bind(owner, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: s.f.MemberID.String(), ResourceId: id.String()})
		ids = append(ids, id)
	}
	reach := func(user uuid.UUID) []uuid.UUID {
		out, err := s.d.Policy.AccessibleResources(owner, s.f.OrgID, user, netip.MustParseAddr("10.1.2.3"), time.Time{})
		require.NoError(t, err)
		return out
	}
	assert.ElementsMatch(t, ids, reach(s.f.MemberID))
	assert.Empty(t, reach(s.f.AdminID))
	for _, role := range []string{"admin", "member"} {
		require.NoError(t, s.system(func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), `WITH r AS (UPDATE support_access_request SET role = $2 WHERE id = $1)
				UPDATE membership SET role = $2 WHERE support_request_id = $1`, s.request, role)
			return err
		}))
		assert.Empty(t, reach(s.staff), role)
	}
}
