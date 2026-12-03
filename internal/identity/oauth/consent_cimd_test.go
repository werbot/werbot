package oauth_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// EnsureAgent answers agentID (for an MCP stand a real agent row).
func (m *fakeAgents) EnsureAgent(_ context.Context, org, user uuid.UUID, clientName string) (uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensured = append(m.ensured, startCall{org: org, user: user, name: clientName})
	return m.agentID, m.err
}

// PreviewAgent answers "claude-code" and limits.
func (m *fakeAgents) PreviewAgent(_ context.Context, org, user uuid.UUID, clientName string) (string, *werbotv1.AgentLimits, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.previewed = append(m.previewed, startCall{org: org, user: user, name: clientName})
	return "claude-code", m.limits, m.err
}

func (m *fakeAgents) ensureCalls() []startCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]startCall(nil), m.ensured...)
}

// TestConsentCIMDShowsAgent: the consent page of a URL client shows its
// document's name and URI, the host of its redirect_uri and the agent the
// consent would create, with its limits; nothing is created yet.
func TestConsentCIMDShowsAgent(t *testing.T) {
	s := newCIMDStand(t)
	_, challenge := pkce()
	id := s.authorize(t, challenge)
	member := cookieAs(s.fx, s.fx.MemberID)

	info, err := s.p.GetAuthRequest(context.Background(), member, id)
	require.NoError(t, err)
	assert.Equal(t, s.doc.clientID, info.ClientID)
	assert.Equal(t, "Claude Code", info.ClientName)
	assert.Equal(t, "https://client.example", info.ClientURI)
	assert.Equal(t, "127.0.0.1", info.Hostname, "client_hostname is the host of redirect_uri")
	assert.Equal(t, "claude-code", info.AgentName)
	assert.True(t, proto.Equal(s.agents.limits, info.Limits))
	assert.Equal(t, []startCall{{org: s.fx.OrgID, user: s.fx.MemberID, name: "Claude Code"}}, s.agents.previewed)
	assert.Empty(t, s.agents.ensureCalls(), "showing the page creates no agent")

	res, err := consentClient(t, s.stand, &member).GetAuthRequest(context.Background(),
		connect.NewRequest(&werbotv1.GetAuthRequestRequest{Id: id.String()}))
	require.NoError(t, err)
	assert.Equal(t, "Claude Code", res.Msg.GetClientName())
	assert.Equal(t, "https://client.example", res.Msg.GetClientUri())
	assert.Equal(t, "claude-code", res.Msg.GetAgentName())
	assert.Equal(t, "127.0.0.1", res.Msg.GetClientHostname())
	assert.True(t, proto.Equal(s.agents.limits, res.Msg.GetLimits()))

	// A document that cannot be resolved now only leaves client_uri empty.
	s.doc.answer(http.StatusInternalServerError, nil)
	_, err = s.pool.Exec(context.Background(), "DELETE FROM oauth_client_metadata")
	require.NoError(t, err)
	info, err = s.p.GetAuthRequest(context.Background(), member, id)
	require.NoError(t, err, "the consent page does not depend on the document")
	assert.Empty(t, info.ClientURI)
	assert.Equal(t, "Claude Code", info.ClientName)
	assert.Equal(t, "claude-code", info.AgentName)

	// werbot-cli: fields 5–8 stay empty.
	cliID := authorize(t, s.srv, challenge, nil)
	res, err = consentClient(t, s.stand, &member).GetAuthRequest(context.Background(),
		connect.NewRequest(&werbotv1.GetAuthRequestRequest{Id: cliID.String()}))
	require.NoError(t, err)
	assert.Empty(t, res.Msg.GetClientName()+res.Msg.GetClientUri()+res.Msg.GetAgentName())
	assert.Nil(t, res.Msg.GetLimits())
}

// TestConsentCIMDDomainNotAllowed: an organization that lists client
// domains refuses other URL clients on Get and Approve, before any agent
// is created or the request changes; a failed domain read is not a refusal
// that lets the client through.
func TestConsentCIMDDomainNotAllowed(t *testing.T) {
	s := newCIMDStandWith(t, func(context.Context, uuid.UUID) ([]string, error) { return []string{"corp.example"}, nil })
	ctx := context.Background()
	_, challenge := pkce()
	id := s.authorize(t, challenge)
	member := cookieAs(s.fx, s.fx.MemberID)

	_, err := s.p.GetAuthRequest(ctx, member, id)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Contains(t, err.Error(), "client domain is not allowed")
	_, err = s.p.ApproveAuthRequest(ctx, member, id)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Empty(t, s.agents.ensureCalls(), "EnsureAgent after a refusal")
	assert.Empty(t, s.agents.previewed)

	var approved bool
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT user_id IS NOT NULL FROM oauth_auth_request WHERE id = $1", id).Scan(&approved))
	assert.False(t, approved)
	var n int
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE action = 'mcp.consent'").Scan(&n))
	assert.Zero(t, n)

	broken := newCIMDStandWith(t, func(context.Context, uuid.UUID) ([]string, error) { return nil, errors.New("db down") })
	bid := broken.authorize(t, challenge)
	_, err = broken.p.ApproveAuthRequest(ctx, cookieAs(broken.fx, broken.fx.MemberID), bid)
	require.Error(t, err)
	assert.Empty(t, broken.agents.ensureCalls(), "a failed domain read approves nothing")
}

// TestApproveCIMDCreatesAgent: consent creates (or finds) the sponsor's
// agent of the client name, binds it to the request and audits mcp.consent;
// the code exchange opens a cli_session of that agent and the client.
func TestApproveCIMDCreatesAgent(t *testing.T) {
	s := newCIMDStand(t)
	ctx := context.Background()
	verifier, challenge := pkce()
	id := s.authorize(t, challenge)
	redirect, err := s.p.ApproveAuthRequest(ctx, cookieAs(s.fx, s.fx.MemberID), id)
	require.NoError(t, err)
	assert.Equal(t, []startCall{{org: s.fx.OrgID, user: s.fx.MemberID, name: "Claude Code"}}, s.agents.ensureCalls())

	var bound uuid.UUID
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT agent_id FROM oauth_auth_request WHERE id = $1", id).Scan(&bound))
	assert.Equal(t, s.agents.agentID, bound)
	var actor uuid.UUID
	var target, data string
	require.NoError(t, s.pool.QueryRow(ctx, `SELECT actor_user_id, target_type || ':' || target_id, data::text
		FROM audit_event WHERE action = 'mcp.consent'`).Scan(&actor, &target, &data))
	assert.Equal(t, s.fx.MemberID, actor)
	assert.Equal(t, "agent:"+bound.String(), target)
	assert.Contains(t, data, `"client_id": "`+s.doc.clientID+`"`)
	assert.Contains(t, data, `"agent_id": "`+bound.String()+`"`)

	loc := callback(t, s.srv, redirect)
	tr := s.token(t, codeForm(loc.Query().Get("code"), verifier, s.resource))
	require.Equal(t, http.StatusOK, tr.Status, tr.Error)
	var agent uuid.UUID
	var client, host string
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT agent_id, client_id, hostname FROM cli_session WHERE id = $1",
		sessionOf(t, tr.AccessToken)).Scan(&agent, &client, &host))
	assert.Equal(t, bound, agent)
	assert.Equal(t, s.doc.clientID, client)
	assert.Equal(t, "Claude Code", host)

	// werbot-cli consent creates no agent.
	cliCode, cliVerifier := login(t, s.stand, s.fx.MemberID)
	require.Equal(t, http.StatusOK, exchangeCode(t, s.srv, cliCode, cliVerifier, testRedirect).Status)
	assert.Len(t, s.agents.ensureCalls(), 1)
}

// TestApproveCIMDRequiresCookie: only a browser session consents to a URL
// client; a Bearer caller gets PermissionDenied and creates no agent.
func TestApproveCIMDRequiresCookie(t *testing.T) {
	s := newCIMDStand(t)
	_, challenge := pkce()
	id := s.authorize(t, challenge)
	bearer := s.fx.Principal(s.fx.MemberID)
	bearer.AuthMethod = principal.AuthMethodOAuth
	_, err := s.p.GetAuthRequest(context.Background(), bearer, id)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	_, err = s.p.ApproveAuthRequest(context.Background(), bearer, id)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Empty(t, s.agents.ensureCalls())
	assert.Empty(t, s.agents.previewed)
}
