package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// startPlanServer is a server whose plans come from the returned source, with an
// organization of an instance admin, without whom no other can be deleted.
func startPlanServer(t *testing.T) (*lifeServer, *flakySource) {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	src := newFlakySource()
	s := &lifeServer{pool: pool, sys: dbtest.SystemPool(t, pool), b: dbtest.Org(t, pool)}
	admin := dbtest.User(t, pool, s.b, principal.RoleOwner)
	_, err := s.sys.Exec(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1", admin)
	require.NoError(t, err)
	s.base = startWithOptions(t, dbURL, Options{LicenseKeys: testLicenseKeys, OrgPlans: src}).api
	return s, src
}

// freshClientIn is clientIn with a second factor that was just confirmed.
func (s *lifeServer) freshClientIn(t *testing.T, org, user uuid.UUID) *http.Client {
	t.Helper()
	hc := clientIn(t, s.sys, org, user)
	_, err := s.sys.Exec(t.Context(), "UPDATE user_session SET mfa_at = now() WHERE org_id = $1 AND user_id = $2", org, user)
	require.NoError(t, err)
	return hc
}

// removal is a procedure that takes away the row id, which live counts, and the
// event it writes. self: it is about the caller's own row.
type removal struct {
	procedure, body, live, event string
	id                           uuid.UUID
	self, stepUp                 bool
}

func removals(tn dbtest.Tenant) []removal {
	row := func(procedure, live, event string, id uuid.UUID) removal {
		return removal{procedure: "/werbot.v1." + procedure, body: `{"id": "` + id.String() + `"}`, live: live, event: event, id: id}
	}
	key := row("SSHKeyService/DeleteSSHKey", "user_ssh_key WHERE id = $1", "ssh_key.delete", tn.SSHKey)
	key.self = true
	binding := row("AccessService/DeleteBinding", "access_binding WHERE id = $1", "access.binding.delete", tn.Binding)
	host := row("HostService/RevokeHost", "ssh_host WHERE id = $1 AND revoked_at IS NULL", "host.revoke", tn.Host)
	hostToken := row("HostService/RevokeJoinToken", "host_join_token WHERE id = $1 AND revoked_at IS NULL", "host_join_token.revoke", tn.HostJoinToken)
	member := row("MemberService/RemoveMember", "membership WHERE user_id = $1", "member.remove", tn.Member)
	member.body = `{"userId": "` + tn.Member.String() + `"}`
	binding.stepUp, host.stepUp, hostToken.stepUp, member.stepUp = true, true, true, true
	return []removal{key, binding, host, hostToken,
		row("GatewayService/RevokeJoinToken", "gateway_join_token WHERE id = $1 AND revoked_at IS NULL", "gateway.join_token.revoke", tn.JoinToken),
		row("GatewayService/DeleteGatewayInstance", "gateway_instance WHERE id = $1", "gateway.instance.delete", tn.Instance),
		row("AgentProfileService/RevokeAgentProfile", "cli_session WHERE id = $1 AND revoked_at IS NULL", "agent.profile.revoke", tn.AgentProfile),
		member}
}

// left counts what the removal r did not take away yet, and its events in org.
func (s *lifeServer) left(t *testing.T, org uuid.UUID, r removal) (rows, events int) {
	t.Helper()
	return countRows(t, s.sys, "SELECT count(*) FROM "+r.live, r.id),
		countRows(t, s.sys, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = $2", org, r.event)
}

// TestFrozenPlanTakesAccessAway: what only takes access away works with a frozen
// plan as with an active one, by its own rules: the second factor, the last owner,
// the event. What could give access back is closed, and so is all of it in a
// suspended organization.
func TestFrozenPlanTakesAccessAway(t *testing.T) {
	s, src := startPlanServer(t)
	active, frozen, suspended := dbtest.NewTenant(t, s.pool, "active"), dbtest.NewTenant(t, s.pool, "frozen"), dbtest.NewTenant(t, s.pool, "suspended")
	src.set(frozen.ID, sdk.Plan{State: sdk.PlanFrozen})
	src.set(suspended.ID, sdk.Plan{State: sdk.PlanFrozen})
	_, err := s.sys.Exec(t.Context(), "UPDATE organization SET state = 'suspended' WHERE id = $1", suspended.ID)
	require.NoError(t, err)

	for _, tn := range []dbtest.Tenant{active, frozen} {
		stale, owner, member := clientIn(t, s.sys, tn.ID, tn.Owner), s.freshClientIn(t, tn.ID, tn.Admin), s.freshClientIn(t, tn.ID, tn.Member)
		_, err := s.sys.Exec(t.Context(), "UPDATE membership SET role = 'owner' WHERE user_id = $1", tn.Admin)
		require.NoError(t, err)
		for _, r := range removals(tn) {
			name := tn.Name + ": " + r.procedure
			hc := owner
			if r.self {
				hc = member
			}
			if r.stepUp {
				_, body := s.ask(t, stale, r.procedure, r.body)
				assert.Contains(t, body, "mfa required", name)
			}
			rows, events := s.left(t, tn.ID, r)
			require.Equal(t, []int{1, 0}, []int{rows, events}, "%s: before", name)
			s.ok(t, hc, r.procedure, r.body)
			rows, events = s.left(t, tn.ID, r)
			assert.Equal(t, []int{0, 1}, []int{rows, events}, name)
		}
		_, err = s.sys.Exec(t.Context(), "UPDATE membership SET role = 'admin' WHERE user_id = $1", tn.Owner)
		require.NoError(t, err)
		_, body := s.ask(t, owner, "/werbot.v1.MemberService/RemoveMember", `{"userId": "`+tn.Admin.String()+`"}`)
		assert.Contains(t, body, "last owner", tn.Name)

		for _, procedure := range []string{"MemberService/InviteMember", "MemberService/ReactivateMember", "MemberService/UpdateMemberRole",
			"AccessService/CreateBinding", "HostService/CreateJoinToken", "GatewayService/CreateJoinToken", "AgentProfileService/CreateAgentProfile",
			"SSHKeyService/AddSSHKey", "TeamService/RemoveTeamMember", "TeamService/DeleteTeam"} {
			_, body := s.ask(t, owner, "/werbot.v1."+procedure, "{}")
			if tn.ID == frozen.ID {
				assert.Contains(t, body, "organization frozen", procedure)
			} else {
				assert.NotContains(t, body, "organization frozen", "control: %s", procedure)
			}
		}
	}

	owner, member := s.freshClientIn(t, suspended.ID, suspended.Owner), s.freshClientIn(t, suspended.ID, suspended.Member)
	for _, r := range removals(suspended) {
		hc := owner
		if r.self {
			hc = member
		}
		_, body := s.ask(t, hc, r.procedure, r.body)
		assert.Contains(t, body, "organization suspended", r.procedure)
		rows, events := s.left(t, suspended.ID, r)
		assert.Equal(t, []int{1, 0}, []int{rows, events}, r.procedure)
	}
	_, body := s.ask(t, owner, "/werbot.v1.OrganizationService/DeleteOrganization", `{"confirmName": "`+suspended.Name+`"}`)
	assert.Contains(t, body, "organization suspended")
}

// TestFrozenPlanToolPins: with a frozen plan an admin gives a changed tool back and
// blocks one; a tool that an admin blocked stays blocked. With an active plan and
// with one that is not known all of it works, in a suspended organization nothing.
func TestFrozenPlanToolPins(t *testing.T) {
	s, src := startPlanServer(t)
	sum := sha256.Sum256([]byte("v2"))
	hash := hex.EncodeToString(sum[:])
	const approve, block = "/werbot.v1.MCPToolService/ApprovePin", "/werbot.v1.MCPToolService/BlockPin"
	for _, c := range []struct {
		name, state     string
		plan            sdk.PlanState
		changed, others string // the refusal of the changed tool and of the blocked one
	}{
		{"unknown", "active", sdk.PlanFrozen, "", ""},
		{"active", "active", sdk.PlanActive, "", ""},
		{"frozen", "active", sdk.PlanFrozen, "", "organization frozen"},
		{"suspended", "suspended", sdk.PlanFrozen, "organization suspended", "organization suspended"},
	} {
		tn := dbtest.NewTenant(t, s.pool, c.name)
		src.set(tn.ID, sdk.Plan{State: c.plan})
		src.down.Store(c.name == "unknown")
		_, err := s.sys.Exec(t.Context(), `INSERT INTO mcp_tool_pin (org_id, resource_id, tool, hash, status, changed_at, decided_at)
			VALUES ($1, $2, 'changed', $3, 'blocked', now(), NULL), ($1, $2, 'blocked', $3, 'blocked', NULL, now())`, tn.ID, tn.Resource, sum[:])
		require.NoError(t, err)
		_, err = s.sys.Exec(t.Context(), "UPDATE organization SET state = $2 WHERE id = $1", tn.ID, c.state)
		require.NoError(t, err)
		owner := s.freshClientIn(t, tn.ID, tn.Owner)
		decide := func(procedure, tool, refusal string) {
			t.Helper()
			code, body := s.ask(t, owner, procedure, `{"resourceId": "`+tn.Resource.String()+`", "tool": "`+tool+`", "hash": "`+hash+`"}`)
			assert.Equal(t, refusal == "", code == http.StatusOK, "%s: %s %s: %s", c.name, procedure, tool, body)
			assert.Contains(t, body, refusal, "%s: %s %s", c.name, procedure, tool)
		}
		decide(approve, "changed", c.changed)
		decide(approve, "blocked", c.others)
		decide(block, "changed", c.changed)
	}
}

// TestFrozenPlanDeleteAndRestore: an owner deletes an organization whose plan is
// frozen as any other: with the second factor and the name, for the same time, and
// it can be restored. After that it is as frozen as before: the core never writes to
// the plan, and the source gets asked again. A plan that changes in between does not
// move the dates of the purge.
func TestFrozenPlanDeleteAndRestore(t *testing.T) {
	s, src := startPlanServer(t)
	const del, restore = "/werbot.v1.OrganizationService/DeleteOrganization", "/werbot.v1.OrganizationService/RestoreOrganization"
	change := func(org uuid.UUID, state sdk.PlanState) {
		t.Helper()
		src.set(org, sdk.Plan{State: state})
		_, err := s.sys.Exec(t.Context(), "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, org.String())
		require.NoError(t, err)
	}
	for name, plan := range map[string]sdk.PlanState{"active": sdk.PlanActive, "frozen": sdk.PlanFrozen} {
		tn := dbtest.NewTenant(t, s.pool, name)
		src.set(tn.ID, sdk.Plan{State: plan})
		team := func(hc *http.Client) string {
			_, body := s.ask(t, hc, "/werbot.v1.TeamService/CreateTeam", `{"name": "`+uuid.NewString()+`"}`)
			return body
		}
		frozen := func(when string) {
			t.Helper()
			body := team(s.freshClientIn(t, tn.ID, tn.Owner))
			assert.Equal(t, name == "frozen", body == `{"code":"failed_precondition","message":"organization frozen: failed precondition"}`, "%s, %s: %s", name, when, body)
		}
		frozen("before")
		confirmed := `{"confirmName": "` + tn.Name + `"}`
		_, body := s.ask(t, clientIn(t, s.sys, tn.ID, tn.Owner), del, confirmed)
		assert.Contains(t, body, "mfa required", name)
		_, body = s.ask(t, s.freshClientIn(t, tn.ID, tn.Admin), del, confirmed)
		assert.Contains(t, body, "permission_denied", name)
		_, body = s.ask(t, s.freshClientIn(t, tn.ID, tn.Owner), del, `{"confirmName": "other"}`)
		assert.Contains(t, body, "type the organization name to confirm", name)
		var gone struct {
			PurgeAfter time.Time `json:"purgeAfter"`
		}
		require.NoError(t, json.Unmarshal([]byte(s.ok(t, s.freshClientIn(t, tn.ID, tn.Owner), del, confirmed)), &gone))
		assert.WithinDuration(t, time.Now().Add(30*24*time.Hour), gone.PurgeAfter, time.Minute, name)
		assert.Contains(t, team(s.freshClientIn(t, tn.ID, tn.Owner)), "organization pending deletion", name)
		for _, state := range []sdk.PlanState{sdk.PlanActive, sdk.PlanFrozen, plan} {
			change(tn.ID, state)
			_, body = s.ask(t, clientIn(t, s.sys, tn.ID, tn.Owner), "/werbot.v1.AuthService/GetSession", "{}")
			assert.Contains(t, body, "pending_deletion", name)
			assert.Equal(t, 1, countRows(t, s.sys, "SELECT count(*) FROM organization WHERE id = $1 AND purge_after = $2 AND purge_started_at IS NULL",
				tn.ID, gone.PurgeAfter), "%s, %s plan", name, state)
		}

		_, body = s.ask(t, clientIn(t, s.sys, tn.ID, tn.Owner), restore, "{}")
		assert.Contains(t, body, "mfa required", name)
		s.ok(t, s.freshClientIn(t, tn.ID, tn.Owner), restore, "{}")
		frozen("restored")
		change(tn.ID, plan)
		frozen("restored, the source is asked again")
	}
}
