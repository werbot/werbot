package app

import (
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sqlclass"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/tunnel"
)

// start starts a session of user on the resource of the pool, as an agent with a run.
func (s supportPolicy) start(t *testing.T, user uuid.UUID, kind, target string, run *uuid.UUID) error {
	t.Helper()
	in := s.starts(user, kind)
	in.Target, in.AgentRunID = target, run
	return s.begin(t, in)
}

// starts is a session of user on the resource of the pool; an exec runs ls.
func (s supportPolicy) starts(user uuid.UUID, kind string) tunnel.SessionStart {
	in := tunnel.SessionStart{OrgID: s.f.OrgID, UserID: user, ResourceID: s.f.ResourceID, GatewayID: s.f.GatewayID, InstanceID: s.f.InstanceID,
		ClientIP: netip.MustParseAddr("10.1.2.3"), Kind: kind}
	if kind == "exec" {
		in.Command = "ls"
	}
	return in
}

// begin starts in on a server of its own.
func (s supportPolicy) begin(t *testing.T, in tunnel.SessionStart) error {
	t.Helper()
	_, err := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Sessions.Start(t.Context(), in)
	return err
}

// refused checks that a session of staff is denied and leaves no row.
func (s supportPolicy) refused(t *testing.T, kind, target string, run *uuid.UUID) {
	t.Helper()
	before := dbtest.Rows(t, s.pool, s.f.OrgID)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(s.start(t, s.staff, kind, target, run)), "%s %s", kind, target)
	assert.Equal(t, before, dbtest.Rows(t, s.pool, s.f.OrgID))
}

// TestSupportStartAsksPolicy: the start of a session of support, whatever its kind, is
// decided by the policy of now with the port of its target; a target without a port is
// refused. A refusal is a denial, also for an agent, and leaves no row. A team and the
// permits for everybody and for this person, by which a member starts, do not count.
func TestSupportStartAsksPolicy(t *testing.T) {
	s := newSupportPolicy(t)
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.staff, "a1"), 10, 4)
	starts := map[string]string{"terminal": "", "exec": "", "stream": "db:5432", "datagram": "db:5432"}
	for kind, target := range starts {
		require.NoError(t, s.start(t, s.f.MemberID, kind, target, nil), "a regular member, %s", kind)
		s.refused(t, kind, target, nil)
	}
	s.refused(t, "exec", "", &run)

	s.bind(s.owner, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: s.staff.String(), ResourceId: s.f.ResourceID.String(),
		Ports: []*connectorv1.PortRange{{Port: 5432}}})
	for kind, target := range starts {
		require.NoError(t, s.start(t, s.staff, kind, target, nil), kind)
	}
	require.NoError(t, s.start(t, s.staff, "exec", "", &run))
	for _, target := range []string{"db:22", "db:0", "db", "", "db:65537", "db:ssh"} {
		s.refused(t, "stream", target, nil)
		s.refused(t, "datagram", target, nil)
	}
}

// TestSupportStartAfterMembership: a regular member who goes and comes back as support after
// a snapshot has read the members and the rules is allowed by that snapshot, for which
// nobody was support. The start of a session is refused all the same, also where the
// earlier membership had a binding or a grant of its own: they went with it.
func TestSupportStartAfterMembership(t *testing.T) {
	for name, permit := range map[string]func(t *testing.T, s supportPolicy){
		"everybody": func(t *testing.T, s supportPolicy) {
			_, err := s.d.Policy.CreateCustomPolicy(s.owner, s.f.OrgID, policy.CustomPolicyInput{Name: "all", Cedar: "permit (principal, action, resource);", Enabled: true})
			require.NoError(t, err)
		},
		"binding": func(t *testing.T, s supportPolicy) { s.bindStaff(t) },
		"grant":   func(t *testing.T, s supportPolicy) { s.f.Grant(t, s.pool, s.staff, s.f.ResourceID, time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSupportPolicy(t)
			dbtest.EndSupport(t, s.pool, s.request)
			s.exec(t, "DELETE FROM custom_policy WHERE org_id = $1", s.f.OrgID)
			s.exec(t, "DELETE FROM access_binding WHERE org_id = $1", s.f.OrgID)
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.f.OrgID, s.staff)
			allow, _ := s.lets(t, s.build(t)(), s.staff)
			require.False(t, allow, "nothing permits it yet")
			permit(t, s)

			rest := s.gate(t, "org_setting") // read after the members and the rules
			result := s.build(t)
			rest.reached(t)
			s.exec(t, "DELETE FROM membership WHERE user_id = $1 AND org_id = $2", s.staff, s.f.OrgID)
			s.request = dbtest.AskSupport(t, s.pool, s.request)
			dbtest.GrantSupport(t, s.pool, s.request)
			rest.open(t)

			allow, _ = s.lets(t, result(), s.staff)
			require.True(t, allow, "by the snapshot")
			s.refused(t, "exec", "", nil)
			s.bindStaff(t)
			assert.NoError(t, s.start(t, s.staff, "exec", "", nil), "named again, as support")
		})
	}
}

// bindStaff binds staff to the resource of the pool.
func (s supportPolicy) bindStaff(t *testing.T) {
	t.Helper()
	s.bind(s.owner, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: s.staff.String(), ResourceId: s.f.ResourceID.String()})
}

// TestSupportStartWithoutAPlace: a long command of support that finds no place to be checked
// in is refused with the reason, as an outage and not as a denial, and leaves no row; a short
// one starts meanwhile.
func TestSupportStartWithoutAPlace(t *testing.T) {
	s := newSupportPolicy(t)
	s.bindStaff(t)
	in := s.starts(s.staff, "exec")
	in.Command = "ls" + strings.Repeat(" /srv", 1000)
	require.NoError(t, s.begin(t, in), "control")

	old := sqlclass.Turns
	sqlclass.Turns = sqlclass.NewQueue(0, 1)
	t.Cleanup(func() { sqlclass.Turns = old })
	before := dbtest.Rows(t, s.pool, s.f.OrgID)
	err := s.begin(t, in) // after sqlclass.WaitLimit
	assert.ErrorContains(t, err, "too many long commands are checked, try again later")
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)))
	assert.Equal(t, before, dbtest.Rows(t, s.pool, s.f.OrgID))
	require.NoError(t, s.start(t, s.staff, "exec", "", nil), "a short command")
}
