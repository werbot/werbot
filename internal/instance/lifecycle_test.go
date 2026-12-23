package instance_test

import (
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// stateOf is the state of tn in the list of the instance admin.
func (s stand) stateOf(t *testing.T, tn werbottest.Tenant) string {
	t.Helper()
	res, err := s.api.ListOrganizations(t.Context(), connect.NewRequest(&werbotv1.ListOrganizationsRequest{}))
	require.NoError(t, err)
	for _, o := range res.Msg.GetOrganizations() {
		if o.GetId() == tn.ID.String() {
			return o.GetState()
		}
	}
	return ""
}

// signedIn reports whether hc has a live session.
func (s stand) signedIn(t *testing.T, hc *http.Client) bool {
	t.Helper()
	_, err := werbotv1connect.NewAuthServiceClient(hc, s.URL).GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
	if err != nil {
		require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	}
	return err == nil
}

// lives are the sessions of one person in tn: a browser, a CLI token and a run
// that this CLI session opened.
type lives struct {
	web, cli *http.Client
	run      uuid.UUID
}

func (s stand) livesIn(t *testing.T, tn werbottest.Tenant, user uuid.UUID) lives {
	t.Helper()
	l := lives{s.ClientAs(t, tn, user), s.BearerAs(t, tn, user, uuid.Nil), tn.AgentRun}
	s.exec(t, `UPDATE agent_run SET cli_session_id = (SELECT id FROM cli_session WHERE org_id = $1 AND user_id = $2 AND revoked_at IS NULL
		ORDER BY created_at DESC LIMIT 1) WHERE id = $3`, tn.ID, user, tn.AgentRun)
	return l
}

func (s stand) requireLives(t *testing.T, l lives, want bool, why string) {
	t.Helper()
	assert.Equal(t, want, s.signedIn(t, l.web), "browser: %s", why)
	assert.Equal(t, want, s.signedIn(t, l.cli), "CLI: %s", why)
	assert.Equal(t, want, s.count(t, "agent_run WHERE id = $1 AND status = 'running'", l.run) == 1, "run: %s", why)
}

// TestDeleteOrganization: the owner deletes the organization with its name and a
// fresh second factor and restores it. The sessions and runs of everybody in it
// end; those of the same person in B go on.
func TestDeleteOrganization(t *testing.T) {
	s := newStand(t)
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", b.ID, a.Member)
	inA, inB := s.livesIn(t, a, a.Member), s.livesIn(t, b, a.Member)
	s.requireLives(t, inA, true, "control: A")
	del := func(hc *http.Client, name string) (*werbotv1.DeleteOrganizationResponse, error) {
		res, err := werbotv1connect.NewOrganizationServiceClient(hc, s.URL).DeleteOrganization(t.Context(),
			connect.NewRequest(&werbotv1.DeleteOrganizationRequest{ConfirmName: name}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	restore := func(hc *http.Client) error {
		_, err := werbotv1connect.NewOrganizationServiceClient(hc, s.URL).RestoreOrganization(t.Context(), connect.NewRequest(&werbotv1.RestoreOrganizationRequest{}))
		return err
	}
	old := func(hc *http.Client) *http.Client {
		s.exec(t, "UPDATE user_session SET mfa_at = now() - interval '6 minutes' WHERE org_id = $1", a.ID)
		return hc
	}

	_, err := del(old(s.ClientAs(t, a, a.Owner)), a.Name)
	assertCode(t, connect.CodePermissionDenied, "mfa required", err, "an old second factor")
	_, err = del(s.ClientAs(t, a, a.Owner), b.Name)
	assertCode(t, connect.CodeInvalidArgument, "type the organization name to confirm", err, "another name")
	_, err = del(s.ClientAs(t, a, a.Admin), a.Name)
	assertCode(t, connect.CodePermissionDenied, "permission denied", err, "an admin of A")
	_, err = del(s.BearerAs(t, a, a.Member, a.AgentRun), a.Name)
	assertCode(t, connect.CodePermissionDenied, "not allowed for agent tokens", err, "an agent")
	require.Equal(t, "active", s.stateOf(t, a))
	s.requireLives(t, inA, true, "nothing was deleted")

	owner := s.ClientAs(t, a, a.Owner)
	res, err := del(owner, a.Name)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(30*24*time.Hour), res.GetPurgeAfter().AsTime(), time.Minute)
	assert.Equal(t, "pending_deletion", s.stateOf(t, a))
	assert.False(t, s.signedIn(t, owner), "the owner too")
	s.requireLives(t, inA, false, "A is deleted")
	s.requireLives(t, inB, true, "the same person in B")
	assert.Equal(t, 1, s.count(t, "agent_run WHERE id = $1 AND end_reason = 'cli_session_revoked'", a.AgentRun))
	assert.Equal(t, "active", s.stateOf(t, b))
	assert.Empty(t, s.events(t, nil), "the installation has no event of an owner")

	assertCode(t, connect.CodePermissionDenied, "mfa required", restore(old(s.ClientAs(t, a, a.Owner))), "an old second factor")
	require.NoError(t, restore(s.ClientAs(t, a, a.Owner)))
	assert.Equal(t, "active", s.stateOf(t, a))
	s.requireLives(t, inA, false, "a restore signs nobody in")
}

// TestInstanceLifecycle: the instance admin suspends, resumes and deletes the
// organizations of others and takes a deletion back that its owner cannot. The own
// organization, the last one of an instance admin, stays. Nobody else does any of it.
func TestInstanceLifecycle(t *testing.T) {
	s := newStand(t)
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	id := func(tn werbottest.Tenant) string { return tn.ID.String() }
	suspend := func(api werbotv1connect.InstanceServiceClient, org string) error {
		_, err := api.SuspendOrganization(t.Context(), connect.NewRequest(&werbotv1.SuspendOrganizationRequest{OrgId: org}))
		return err
	}
	resume := func(api werbotv1connect.InstanceServiceClient, org string) error {
		_, err := api.ResumeOrganization(t.Context(), connect.NewRequest(&werbotv1.ResumeOrganizationRequest{OrgId: org}))
		return err
	}
	del := func(api werbotv1connect.InstanceServiceClient, org string) error {
		res, err := api.DeleteOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceDeleteOrganizationRequest{OrgId: org}))
		if err == nil {
			assert.WithinDuration(t, time.Now().Add(30*24*time.Hour), res.Msg.GetPurgeAfter().AsTime(), time.Minute)
		}
		return err
	}
	live := s.livesIn(t, a, a.Member)

	require.NoError(t, suspend(s.api, id(a)))
	assert.Equal(t, "suspended", s.stateOf(t, a))
	s.requireLives(t, live, false, "A is suspended")
	assertCode(t, connect.CodeFailedPrecondition, "organization suspended", suspend(s.api, id(a)), "again")
	require.NoError(t, resume(s.api, id(a)))
	assert.Equal(t, "active", s.stateOf(t, a))
	assertCode(t, connect.CodeFailedPrecondition, "organization is active", resume(s.api, id(a)), "again")
	require.NoError(t, suspend(s.api, id(a)))
	require.NoError(t, del(s.api, id(a)), "a suspended one")
	assert.Equal(t, "pending_deletion", s.stateOf(t, a))
	_, err := werbotv1connect.NewOrganizationServiceClient(s.ClientAs(t, a, a.Owner), s.URL).RestoreOrganization(t.Context(),
		connect.NewRequest(&werbotv1.RestoreOrganizationRequest{}))
	assertCode(t, connect.CodeFailedPrecondition, "only an instance admin can restore this organization", err, "its owner")
	require.NoError(t, resume(s.api, id(a)))

	assertCode(t, connect.CodeFailedPrecondition, "the last organization of an instance admin cannot be deleted", del(s.api, s.OrgID.String()), "the own one")
	assertCode(t, connect.CodeNotFound, "organization not found", suspend(s.api, uuid.NewString()), "unknown")
	assertCode(t, connect.CodeInvalidArgument, "org_id", suspend(s.api, "x"), "no id")
	var actions []string
	for _, e := range s.events(t, nil) {
		actions = append(actions, e.Action)
		assert.Equal(t, s.OwnerID, *e.Actor)
		assert.Equal(t, []any{id(a), a.Name}, []any{e.Data["org_id"], e.Data["name"]})
	}
	assert.Equal(t, []string{"instance.org.suspend", "instance.org.resume", "instance.org.suspend", "instance.org.delete", "instance.org.resume"}, actions)

	c := s.NewOrg(t, "c")
	live = s.livesIn(t, c, c.Member)
	s.requireLives(t, live, true, "control: C is active")
	require.NoError(t, del(s.api, id(c)), "an active one")
	s.requireLives(t, live, false, "C is deleted")

	ofB := werbotv1connect.NewInstanceServiceClient(s.ClientAs(t, b, b.Owner), s.URL)
	for name, call := range map[string]func(werbotv1connect.InstanceServiceClient, string) error{"suspend": suspend, "resume": resume, "delete": del} {
		for who, org := range map[string]string{"its own": id(b), "A": id(a)} {
			assertCode(t, connect.CodePermissionDenied, "instance admin required", call(ofB, org), name+" by an owner: "+who)
		}
	}
	assert.Equal(t, []string{"active", "active"}, []string{s.stateOf(t, a), s.stateOf(t, b)})
	assert.True(t, s.signedIn(t, s.Client), "the instance admin in the own organization")
}

// TestDeleteOnlyOrganization: the owner of the only organization, who is the instance
// admin, hears that no other one has an owner, by both methods.
func TestDeleteOnlyOrganization(t *testing.T) {
	s := newStand(t)
	const text = "this organization cannot be deleted: no other organization that is not being deleted has an active owner"
	name := func() (name string) {
		require.NoError(t, s.Pool.QueryRow(t.Context(), "SELECT name FROM organization WHERE id = $1", s.OrgID).Scan(&name))
		return name
	}()
	_, err := s.api.DeleteOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceDeleteOrganizationRequest{OrgId: s.OrgID.String()}))
	assertCode(t, connect.CodeFailedPrecondition, text, err, "as the instance admin")
	_, err = werbotv1connect.NewOrganizationServiceClient(s.Client, s.URL).DeleteOrganization(t.Context(),
		connect.NewRequest(&werbotv1.DeleteOrganizationRequest{ConfirmName: name}))
	assertCode(t, connect.CodeFailedPrecondition, text, err, "as the owner")
}
