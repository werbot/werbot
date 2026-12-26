package policy

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompileDisabledMembers: disabled users give exactly one
// member:disabled forbid at the end of the text, users ascending; none give
// no such policy; the text is deterministic.
func TestCompileDisabledMembers(t *testing.T) {
	s := snap()
	s.DisabledUsers = []uuid.UUID{otherID, userID}
	_, text, err := Compile(s)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(text, "member:disabled"))
	assert.True(t, strings.HasSuffix(text, `@id("member:disabled")
forbid (principal, action, resource)
when { [Werbot::User::"`+userID.String()+`", Werbot::User::"`+otherID.String()+`"].contains(principal) };

`), text)
	assert.Less(t, strings.Index(text, "agent:baseline:frozen"), strings.Index(text, "member:disabled"), "after the agent baseline")
	_, again, err := Compile(s)
	require.NoError(t, err)
	assert.Equal(t, text, again)

	_, none, err := Compile(snap())
	require.NoError(t, err)
	assert.NotContains(t, none, "member:disabled")
}

// TestDisabledMemberDenied: a disabled user is denied through a direct and
// a team binding, and so is the agent the user sponsors; another user and
// another sponsor's agent keep their access.
func TestDisabledMemberDenied(t *testing.T) {
	direct := agentSnap()
	team := snap()
	team.Bindings[0].SubjectType, team.Bindings[0].SubjectID = "team", teamID
	viaTeam := req("10.1.2.3", "DE", "")
	viaTeam.TeamIDs = []uuid.UUID{teamID}
	cases := map[string]struct {
		s Snapshot
		r Request
	}{
		"direct": {direct, req("10.1.2.3", "DE", "")},
		"team":   {team, viaTeam},
		"agent":  {direct, agentReq("read")},
	}
	for name, c := range cases {
		require.True(t, authorize(t, c.s, c.r).Allow, "positive control: "+name)
		c.s.DisabledUsers = []uuid.UUID{userID}
		d := authorize(t, c.s, c.r)
		assert.False(t, d.Allow, name)
		assert.Contains(t, d.Reasons, "member:disabled", name)
	}
	direct.DisabledUsers = []uuid.UUID{userID}
	otherUser := req("10.1.2.3", "DE", "")
	otherUser.UserID = otherID
	assert.True(t, authorize(t, direct, otherUser).Allow, "another user")
	assert.True(t, authorize(t, direct, asAgent(execReq("read"), agent2ID, otherID)).Allow, "another sponsor's agent")
}

// fakeMembers is a MemberSource of each organization's disabled users.
type fakeMembers map[uuid.UUID][]uuid.UUID

func (f fakeMembers) DisabledMembers(_ context.Context, orgID uuid.UUID, _ []uuid.UUID) ([]uuid.UUID, error) {
	return f[orgID], nil
}

// TestSnapshotDisabledUsers: Snapshot takes DisabledUsers from Deps.Members,
// and CheckAccess denies a disabled user.
func TestSnapshotDisabledUsers(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	e.bind(e.org, e.owner, r)
	d, err := e.svc.CheckAccess(e.ctx, e.org, e.owner, r, ip10, time.Time{}, 0)
	require.NoError(t, err)
	require.True(t, d.Allow, "positive control")

	e.svc = New(Deps{Pool: e.pool, Resources: e.res, Bindings: e.binds, Teams: noTeams{},
		Members: fakeMembers{e.org: {e.owner}}, Logger: slog.New(slog.DiscardHandler)})
	snap, err := e.svc.Snapshot(e.ctx, e.org)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{e.owner}, snap.DisabledUsers)
	d, err = e.svc.CheckAccess(e.ctx, e.org, e.owner, r, ip10, time.Time{}, 0)
	require.NoError(t, err)
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reasons, "member:disabled")
}
