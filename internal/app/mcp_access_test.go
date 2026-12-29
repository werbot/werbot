package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/tunnel"
)

// tokenCalls counts the requests the authorization server's token endpoint got.
func (s mcpStage) tokenCalls() int { return s.as.Paths()["/token"] }

// The gateway names the member of a session: a member the server's own
// policy does not let reach the resource gets no token and no assertion, at
// start and at refresh, and the token endpoint is not asked.
func TestMCPCredentialsNeedAccess(t *testing.T) {
	s := newMCPStage(t)
	stranger := dbtest.User(t, s.pool, s.f.OrgID, "member")
	jira, signed := s.mcpRes(t, "oauth"), s.mcpRes(t, "assertion")
	s.connectUser(t, s.f.MemberID, jira)
	calls := s.tokenCalls()
	for _, res := range []uuid.UUID{jira, signed} {
		sec, err := s.reveal(stranger, res, nil)
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a forged user_id")
		assert.Empty(t, sec.Value)
		s.age(t)
		sec, _, err = s.refresh(s.gw(), s.session(t, stranger, res, nil))
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a refresh of a forged user_id")
		assert.Empty(t, sec.Value)
	}
	assert.Equal(t, calls, s.tokenCalls(), "the token endpoint was asked")
}

// A member who loses the binding, or leaves the organization, while a
// session stays open gets no new credential.
func TestMCPRefreshAfterAccessLost(t *testing.T) {
	s := newMCPStage(t)
	jira, signed := s.mcpRes(t, "oauth"), s.mcpRes(t, "assertion")
	s.connectUser(t, s.f.MemberID, jira)
	sid := s.session(t, s.f.MemberID, jira, nil)
	s.exec(t, "DELETE FROM access_binding WHERE resource_id = $1", jira)
	calls := s.tokenCalls()
	s.age(t)
	sec, _, err := s.refresh(s.gw(), sid)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a member without the binding")
	assert.Empty(t, sec.Value)
	assert.Equal(t, calls, s.tokenCalls(), "the token endpoint was asked")

	sid = s.session(t, s.f.OtherMemberID, signed, nil)
	_, _, err = s.refresh(s.gw(), sid)
	require.NoError(t, err)
	s.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.f.OrgID, s.f.OtherMemberID)
	sec, _, err = s.refresh(s.gw(), sid)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a removed member")
	assert.Empty(t, sec.Value)
}

// An agent gets a credential only where both its sponsor and the agent may
// connect: a policy that forbids the agent refuses it, the sponsor still
// gets one.
func TestMCPCredentialsAgentAccess(t *testing.T) {
	s := newMCPStage(t)
	signed := s.mcpRes(t, "assertion")
	_, run := s.run(t, s.f.MemberID, "a1", 10)
	_, err := s.reveal(s.f.MemberID, signed, &run)
	require.NoError(t, err)
	owner := principal.With(context.Background(), principal.Principal{UserID: s.f.OwnerID, OrgID: s.f.OrgID, Role: "owner"})
	_, err = s.stage4.d.Policy.CreateCustomPolicy(owner, s.f.OrgID, policy.CustomPolicyInput{Name: "no agents", Enabled: true,
		Cedar: `forbid (principal is Werbot::Agent, action == Werbot::Action::"mcp.connect", resource == Werbot::Resource::"` + signed.String() + `");`})
	require.NoError(t, err)
	sec, err := s.reveal(s.f.MemberID, signed, &run)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an agent the policy forbids")
	assert.Empty(t, sec.Value)
	_, err = s.reveal(s.f.MemberID, signed, nil)
	require.NoError(t, err, "the sponsor")
}

// A resource that asks for a second factor is within reach: the gateway has asked for it, and
// the server gives the credential.
func TestMCPCredentialsBehindSecondFactor(t *testing.T) {
	s := newMCPStage(t)
	signed := s.mcpRes(t, "assertion")
	owner := principal.With(context.Background(), principal.Principal{UserID: s.f.OwnerID, OrgID: s.f.OrgID, Role: "owner"})
	_, err := s.stage4.d.Policy.CreateMFARule(owner, s.f.OrgID, policy.MFARuleInput{Name: "all", Subjects: policy.Subjects{AllUsers: true},
		Selector: policy.Selector{ResourceIDs: []uuid.UUID{signed}}, MaxAge: time.Hour, Strength: "any"})
	require.NoError(t, err)
	d, err := s.stage4.d.Policy.CheckAccess(owner, s.f.OrgID, s.f.MemberID, signed, netip.MustParseAddr("10.0.0.1"), time.Time{}, 0)
	require.NoError(t, err)
	require.False(t, d.Allow, "control: the rule applies")
	sec, err := s.reveal(s.f.MemberID, signed, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, sec.Value)
}

// An approved write of an agent's mcp session never gets the stored
// oauth_client_secret.
func TestMCPWriteCredentialNeverRevealsClientSecret(t *testing.T) {
	s := newMCPStage(t)
	clientSecret := []byte("client-secret-marker")
	jira := s.mcpRes(t, "oauth")
	require.NoError(t, s.stage4.d.Credential.Set(context.Background(), s.f.OrgID, jira, credential.SlotPrimary, connector.CredentialOAuthClientSecret, clientSecret))
	_, run := s.run(t, s.f.MemberID, "a1", 10)
	sid := s.session(t, s.f.MemberID, jira, &run)
	sha := sha256.Sum256([]byte("UPDATE t SET a = 1"))
	approval := writeEnv{agentStage: s.agentStage}.approval(t, run, jira, s.f.InstanceID, sha[:], "approved", time.Minute)
	sec, err := s.d.Credentials.WriteCredential(context.Background(), s.gw(), sid, approval, sha[:])
	wantConnect(t, err, connect.CodePermissionDenied, "credential not served to gateways")
	if bytes.Contains(sec.Value, clientSecret) {
		t.Fatal("the client secret reached the gateway")
	}
}

// Without the upstream client and the signing key (serve sets both) an
// oauth or assertion session is Unavailable, before any lookup.
func TestMCPCredentialsNotServed(t *testing.T) {
	for _, mode := range []string{"oauth", "assertion"} {
		res := inventory.Resource{ID: uuid.New(), Type: "mcp", Config: &mcpv1.Config{AuthMode: mode}}
		_, _, err := tunnelCredentials{}.mcpSecret(context.Background(), tunnel.SessionStart{}, res, false)
		wantConnect(t, err, connect.CodeUnavailable, "mcp credentials not served")
	}
}
