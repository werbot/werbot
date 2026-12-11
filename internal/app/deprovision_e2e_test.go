//go:build unix

package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// A SCIM deprovisioning cuts the member's SSH session within the terminate
// budget, refuses new connections and the CLI refresh; a reactivation brings
// the team binding back.
func TestE2EDeprovisionTerminatesSSH(t *testing.T) {
	s := startStack(t)
	ctx := context.Background()
	alice, org := uuid.MustParse(s.alice), s.orgID(t)
	dbtest.User(t, s.pool, org, principal.RoleOwner) // a second owner: alice is not the last one
	box := s.teamResource(t, "box")
	home, p := s.cliLogin(t, false)
	require.NoError(t, refreshCLI(t, home, p), "control: the CLI profile refreshes")
	svc := s.services(t)
	wait := s.shell(t, s.key, "alice+box")
	sid := s.liveSession(t, "ssh", box)
	inOrg := func(fn func(tx pgx.Tx) error) { require.NoError(t, dbx.InOrg(ctx, s.pool, org, uuid.Nil, fn)) }

	start := time.Now()
	inOrg(func(tx pgx.Tx) error {
		return svc.Identity.Deprovision(ctx, tx, org, alice, identity.ReasonSCIM, "scim:e2e")
	})
	closedWithin(t, wait, terminateWithin)
	t.Logf("deprovision → SSH session closed in %v", time.Since(start))
	_, reason := s.sessionEndOf(t, sid)
	assert.Contains(t, []string{"terminated", "access_revoked"}, reason)
	assert.Equal(t, 1, s.count(t, "SELECT count(*) FROM session WHERE id = $1 AND terminate_reason = 'deprovision'", sid),
		"the deprovisioning asked for the terminate")

	_, _, err := s.dial(s.gwSSH, "alice+box", s.key)
	require.ErrorContains(t, err, "unable to authenticate", "a disabled member's key opens no connection")
	assert.ErrorIs(t, refreshCLI(t, home, p), clientauth.ErrLoginRequired, "the refresh is invalid_grant")
	assert.Equal(t, 1, s.count(t, "SELECT count(*) FROM cli_session WHERE user_id = $1 AND revoke_reason = 'deprovision'", alice))

	inOrg(func(tx pgx.Tx) error { return svc.Identity.Reactivate(ctx, tx, org, alice, "e2e") })
	require.Eventually(t, func() bool { return s.allowed(t, s.key, "alice+box") }, settle, 100*time.Millisecond,
		"the team binding works again")
}

// A membership disabled behind the terminate path (a raw UPDATE) still ends
// the open session with the next snapshot, and the open connection gets no
// new channel.
func TestE2EDisabledMemberNewChannelDenied(t *testing.T) {
	s := startStack(t)
	ctx := context.Background()
	srv := s.addResource(t, "srv", "ssh")
	key, _, bob := s.addMember(t, "bob")
	_, err := s.api.acc.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: bob.String(), ResourceId: srv.String()}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.allowed(t, key, "bob+srv") }, settle, 100*time.Millisecond)
	c, _, err := s.dial(s.gwSSH, "bob+srv", key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	wait := shellOn(t, c)
	sid := s.liveSession(t, "ssh", srv)
	out, err := run(c, "echo second")
	require.NoError(t, err)
	require.Equal(t, "second\n", out, "control: a second channel works while enabled")

	called := time.Now()
	_, err = s.pool.Exec(ctx, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", bob)
	require.NoError(t, err)
	closedWithin(t, wait, 5*time.Second)
	endedAt, reason := s.sessionEndOf(t, sid)
	assert.Equal(t, "access_revoked", reason)
	assert.LessOrEqual(t, endedAt.Sub(called), terminateWithin, "the snapshot ends the session within 2s")

	out, err = run(c, "echo after")
	assert.Error(t, err, "a new channel in the open connection is refused")
	assert.Equal(t, "Access denied\r\n", out)
}

// sessionEndOf waits up to 10s for session sid to end and returns its end
// time and reason.
func (s *stack) sessionEndOf(t *testing.T, sid uuid.UUID) (endedAt time.Time, reason string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var at *time.Time
		require.NoError(c, s.pool.QueryRow(context.Background(), "SELECT ended_at, coalesce(end_reason, '') FROM session WHERE id = $1",
			sid).Scan(&at, &reason))
		require.NotNil(c, at, "session still open")
		endedAt = *at
	}, 10*time.Second, 50*time.Millisecond)
	return endedAt, reason
}

// orgID is the organization of alice.
func (s *stack) orgID(t *testing.T) uuid.UUID {
	t.Helper()
	var org uuid.UUID
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT org_id FROM membership WHERE user_id = $1", s.alice).Scan(&org))
	return org
}

// teamResource adds the ssh resource name bound only to the team "ops" of
// alice and waits until the gateway lets alice in.
func (s *stack) teamResource(t *testing.T, name string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := s.createResource(t, s.gatewayID, name, "ssh", s.sshConfigOf(t), s.target.Password, false)
	teams := werbotv1connect.NewTeamServiceClient(s.aliceHTTP(t), s.url)
	team, err := teams.CreateTeam(ctx, connect.NewRequest(&werbotv1.CreateTeamRequest{Name: "ops"}))
	require.NoError(t, err)
	_, err = teams.AddTeamMember(ctx, connect.NewRequest(&werbotv1.AddTeamMemberRequest{TeamId: team.Msg.GetTeam().GetId(), UserId: s.alice}))
	require.NoError(t, err)
	_, err = s.api.acc.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "team", SubjectId: team.Msg.GetTeam().GetId(), ResourceId: id.String()}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.allowed(t, s.key, "alice+"+name) }, settle, 100*time.Millisecond)
	return id
}

// refreshCLI marks the access token of p as expired on disk and asks the
// profile for a token, which refreshes it.
func refreshCLI(t *testing.T, home string, p *clientauth.Profile) error {
	t.Helper()
	file := filepath.Join(clientauth.Dir(home, p.Server), "profile.json")
	raw, err := os.ReadFile(file) //nolint:gosec // test temp dir
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	doc["access_expiry"] = time.Now().Add(-time.Minute).UTC()
	raw, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	cur, err := clientauth.Current(home, env(nil))
	require.NoError(t, err)
	_, err = cur.Token(context.Background())
	return err
}
