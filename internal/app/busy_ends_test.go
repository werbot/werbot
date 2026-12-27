package app

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestEndsAnswerBusy: every way of the API in which somebody loses an access meets a row that
// others hold until the database gives up the wait (55P03). The answer is 503 with Retry-After,
// never "internal error", and nothing has changed; the same call gets through later.
func TestEndsAnswerBusy(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	srv := &supportServer{lifeServer: &lifeServer{pool: pool, sys: dbtest.SystemPool(t, pool)}, customer: dbtest.NewFullTenant(t, pool, "customer")}
	c := srv.customer
	srv.quiet(t, c.ID)
	srv.base = startLicensed(t, dbURL+"&lock_timeout=200").api
	s := newSupportRPC(t, srv)
	olaf, gone := dbtest.User(t, pool, s.home, "owner"), dbtest.User(t, pool, s.home, "member")
	s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", olaf)
	s.exec(t, "UPDATE users SET email = 'gone@example.test' WHERE id = $1", gone)
	s.exec(t, "UPDATE session SET ended_at = NULL WHERE id = $1", c.Session)
	owner, admin := s.fresh(t, c.ID, c.Owner), s.fresh(t, c.ID, c.Admin)

	about := func(field string, id uuid.UUID, more ...string) string {
		return `{"` + field + `": "` + id.String() + `"` + strings.Join(more, "") + `}`
	}
	const account, member, organization = "users WHERE id = $1", "membership WHERE user_id = $1", "organization WHERE id = $1"
	for _, way := range []struct {
		procedure, body string
		hc              *http.Client
		row             string // which others hold
		id              uuid.UUID
	}{
		{"SessionService/TerminateSession", about("id", c.Session, `, "reason": "over"`), owner, "session WHERE id = $1", c.Session},
		{"AccessRequestService/RevokeGrant", about("id", c.Grant), owner, "access_grant WHERE id = $1", c.Grant},
		{"AgentService/EndRun", about("id", c.AgentRun), owner, "agent_run WHERE id = $1", c.AgentRun},
		{"AgentProfileService/RevokeAgentProfile", about("id", c.AgentProfile), owner, "cli_session WHERE id = $1", c.AgentProfile},
		{"CLISessionService/RevokeCLISession", about("id", c.CLISession), owner, "cli_session WHERE id = $1", c.CLISession},
		{"AccessService/DeleteBinding", about("id", c.Binding), owner, "access_binding WHERE id = $1", c.Binding},
		{"LockService/CreateLock", about("targetId", c.Member, `, "targetType": "user", "reason": "left"`), owner, organization, c.ID},
		{"TeamService/RemoveTeamMember", about("teamId", c.Team, `, "userId": "`, c.Member.String(), `"`), owner, "team_member WHERE team_id = $1", c.Team},
		{"TeamService/DeleteTeam", about("id", c.Team), owner, "team WHERE id = $1", c.Team},
		{"AgentService/DeleteAgent", about("id", c.Agent), owner, "agent WHERE id = $1", c.Agent},
		{"AuthService/Logout", "{}", admin, "user_session WHERE user_id = $1", c.Admin},
		{"MemberService/UpdateMemberRole", about("userId", c.Admin, `, "role": "ROLE_MEMBER"`), owner, member, c.Admin},
		{"MemberService/RemoveMember", about("userId", c.Admin), owner, member, c.Admin},
		{"SupportAccessService/EndAccess", "", s.samHome, member, s.sam},
		{"SupportAccessService/RevokeAccess", "", owner, member, s.sam},
		{"InstanceService/DeleteUser", `{"email": "gone@example.test"}`, s.samHome, account, gone},
		{"InstanceService/RemoveInstanceAdmin", about("userId", olaf), s.samHome, account, olaf},
		{"InstanceService/SuspendOrganization", about("orgId", c.ID), s.samHome, organization, c.ID},
		{"InstanceService/DeleteOrganization", about("orgId", c.ID), s.samHome, organization, c.ID},
	} {
		t.Run(way.procedure, func(t *testing.T) {
			if way.body == "" {
				way.body = byID(s.active(t))
			}
			held, err := s.sys.Begin(t.Context())
			require.NoError(t, err)
			defer held.Rollback(t.Context()) //nolint:errcheck // a no-op after the first one
			tag, err := held.Exec(t.Context(), "SELECT FROM "+way.row+" FOR UPDATE", way.id)
			require.NoError(t, err)
			require.NotZero(t, tag.RowsAffected(), "somebody holds a row")
			before := dbtest.Rows(t, s.sys, c.ID)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.base+"/werbot.v1."+way.procedure, strings.NewReader(way.body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			res, err := way.hc.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.NoError(t, res.Body.Close())
			assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode, "%s", body)
			assert.Equal(t, "5", res.Header.Get("Retry-After"))
			assert.Contains(t, string(body), "try again")
			assert.Equal(t, before, dbtest.Rows(t, s.sys, c.ID))

			require.NoError(t, held.Rollback(t.Context()))
			s.ok(t, way.hc, "/werbot.v1."+way.procedure, way.body)
		})
	}
}
