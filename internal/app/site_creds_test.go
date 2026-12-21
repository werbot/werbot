package app

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/tunnel"
)

// siteSession starts a session of MemberID on resource: an https session
// linked to an app session of a new login when linked, else a stream (as
// werbot connect opens one).
func (s appsStage) siteSession(t *testing.T, resource uuid.UUID, linked bool) (session, app uuid.UUID) {
	t.Helper()
	st := s.httpStart(s.f.MemberID, uuid.Nil)
	st.ResourceID, st.AppSessionID, st.Kind, st.Front, st.Transport = resource, nil, "stream", "", ""
	if linked {
		st.Kind, st.Front, st.Transport = "http", "https", "internal"
		ref, _, err := s.d.Apps.RedeemCode(context.Background(), s.gw(), resource, s.code(t, resource), appsTestState)
		require.NoError(t, err)
		app, st.AppSessionID = ref.ID, &ref.ID
	}
	id, err := s.d.Sessions.Start(context.Background(), st)
	require.NoError(t, err)
	return id, app
}

// A site with jwt gets a new ES256 assertion of the provider's key: aud
// urn:werbot:resource:<id>, sub the member, sid its app session (else the
// session), a 300 s lifetime and only the claims jwt_claims lists; an
// agent's names its sponsor, agent and run while the policy lets it connect. A site without jwt is
// FailedPrecondition, another pool's instance PermissionDenied.
func TestRefreshCredentialSiteAssertion(t *testing.T) {
	s := newAppsStage(t)
	var team string
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT name FROM team WHERE id = $1",
		dbtest.Team(t, s.pool, s.f.OrgID, s.f.MemberID)).Scan(&team))
	email := s.siteRes(t, "mail", &sitev1.Config{Upstream: "http://upstream.example.test:8080", Jwt: true, JwtClaims: []string{"email"}})
	groups := s.siteRes(t, "grp", &sitev1.Config{Upstream: "http://upstream.example.test:8080", Jwt: true, JwtClaims: []string{"groups"}})

	id, app := s.siteSession(t, email, true)
	sec, exp, err := s.refresh(s.gw(), id)
	require.NoError(t, err)
	assert.Equal(t, "assertion", sec.Kind)
	c := s.claims(t, sec.Value)
	assert.Equal(t, testIssuer, c["iss"])
	assert.Equal(t, "urn:werbot:resource:"+email.String(), c["aud"])
	assert.Equal(t, s.f.MemberID.String(), c["sub"])
	assert.Equal(t, app.String(), c["sid"])
	assert.InDelta(t, 300, c["exp"].(float64)-c["iat"].(float64), 0)
	assert.Equal(t, int64(c["exp"].(float64)), exp.Unix())
	assert.NotEmpty(t, c["email"])
	assert.NotContains(t, c, "groups")
	assert.NotContains(t, c, "agent")
	jti, err := uuid.Parse(c["jti"].(string))
	require.NoError(t, err)
	assert.Equal(t, uuid.Version(7), jti.Version())

	id, _ = s.siteSession(t, groups, false)
	sec, _, err = s.refresh(s.gw(), id)
	require.NoError(t, err)
	c = s.claims(t, sec.Value)
	assert.Equal(t, id.String(), c["sid"], "a session without an app session")
	assert.Equal(t, []any{team}, c["groups"])
	assert.NotContains(t, c, "email")

	cli := s.certIdentity(t, s.f.MemberID).CLISessionID
	agent, run := s.run(t, s.f.MemberID, "a1", 10)
	ref, err := s.d.Apps.RedeemToken(context.Background(), s.gw(), email,
		s.accessToken(t, s.f.OrgID, s.f.MemberID, cli, agentClaims(agent, run)))
	require.NoError(t, err)
	st := s.httpStart(s.f.MemberID, ref.ID)
	st.ResourceID, st.AgentRunID = email, &run
	id, err = s.d.Sessions.Start(context.Background(), st)
	require.NoError(t, err)
	sec, _, err = s.refresh(s.gw(), id)
	require.NoError(t, err, "the agent baseline opens a site")
	c = s.claims(t, sec.Value)
	assert.Equal(t, s.f.MemberID.String(), c["sub"], "an agent's names its sponsor")
	assert.Equal(t, agent.String(), c["agent"])
	assert.Equal(t, run.String(), c["run"])
	_, err = s.stage4.d.Policy.CreateCustomPolicy(s.owner(), s.f.OrgID, policy.CustomPolicyInput{Name: "no agents on mail", Enabled: true,
		Cedar: `forbid (principal is Werbot::Agent, action == Werbot::Action::"site.connect", resource == Werbot::Resource::"` + email.String() + `");`})
	require.NoError(t, err)
	_, _, err = s.refresh(s.gw(), id)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an agent the policy refuses")

	id, _ = s.siteSession(t, s.site, false)
	_, _, err = s.refresh(s.gw(), id)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, "credential cannot be refreshed", err.(*connect.Error).Message())

	id, _ = s.siteSession(t, email, false)
	_, _, err = s.refresh(tunnel.Gateway{ID: s.f.OtherGatewayID, InstanceID: s.f.InstanceID, OrgID: s.f.OrgID}, id)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an instance of another pool")
}
