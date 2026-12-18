package app

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"log/slog"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

const appsWebURL = "https://werbot.example.test"

// appsStage is an mcpStage whose pool GatewayID (a new one, with the
// instance InstanceID) has an apps domain and a site resource, whose tunnel adapters take access tokens of the provider
// and whose MemberID has a browser session.
type appsStage struct {
	mcpStage
	site, userSession uuid.UUID
	cert, key         []byte
}

func newAppsStage(t *testing.T) appsStage {
	t.Helper()
	s := appsStage{mcpStage: newMCPStage(t)}
	svc := s.stage4.d
	p, err := oauth.New(s.pool, svc.MCP.keys, svc.Identity, nil, oauth.Config{Issuer: testIssuer, WebURL: testIssuer})
	require.NoError(t, err)
	svc.MCP.webURL = appsWebURL
	s.d = newTunnelDeps(svc, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	s.d.Apps = newTunnelApps(svc, p)
	gw, err := svc.Gateways.Create(s.owner(), "edge") // a seeded pool has no host key to show
	require.NoError(t, err)
	s.f.GatewayID, s.f.InstanceID = gw.ID, dbtest.Instance(t, s.pool, s.f.OrgID, gw.ID)
	s.cert, s.key = wildcardCert(t)
	_, err = svc.Gateways.SetAppsDomain(s.owner(), inventory.SetAppsDomainInput{GatewayID: s.f.GatewayID, Domain: testAppsDomain,
		CertPEM: s.cert, KeyPEM: s.key})
	require.NoError(t, err)
	s.site = s.siteRes(t, "grafana", &sitev1.Config{Upstream: "http://upstream.example.test:8080"})
	require.NoError(t, s.pool.QueryRow(context.Background(), `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES (sha256(gen_random_uuid()::text::bytea), $1, $2, now() + interval '1 day') RETURNING id`, s.f.MemberID, s.f.OrgID).
		Scan(&s.userSession))
	return s
}

func (s appsStage) owner() context.Context {
	return principal.With(context.Background(), principal.Principal{UserID: s.f.OwnerID, OrgID: s.f.OrgID, Role: "owner"})
}

// siteRes creates a site resource of the fixture pool bound to both members.
func (s appsStage) siteRes(t *testing.T, name string, cfg *sitev1.Config) uuid.UUID {
	t.Helper()
	r, err := s.stage4.d.Inventory.Create(s.owner(), s.f.OrgID, inventory.CreateInput{Name: name, Type: "site", GatewayID: &s.f.GatewayID, Config: cfg})
	require.NoError(t, err)
	for _, u := range []uuid.UUID{s.f.MemberID, s.f.OtherMemberID} {
		s.bindUser(t, u, r.ID)
	}
	return r.ID
}

// code is a login code of MemberID's browser session for resource with state.
func (s appsStage) code(t *testing.T, resource uuid.UUID) string {
	t.Helper()
	p := principal.Principal{UserID: s.f.MemberID, OrgID: s.f.OrgID, Role: "member", SessionID: s.userSession, AuthMethod: principal.AuthMethodCookie}
	raw, err := s.stage4.d.Sessions.OpenApp(principal.With(context.Background(), p), p,
		session.OpenAppInput{ResourceID: resource, Next: "/", State: appsTestState})
	require.NoError(t, err)
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u.Query().Get("code")
}

const appsTestState = "c3RhdGUtb2YtdGhlLWJyb3dzZXItYWJjZGVmZ2hpams"

// login redeems a new code on the fixture pool: the app session and its token.
func (s appsStage) login(t *testing.T) (tunnel.AppRef, string) {
	t.Helper()
	ref, token, err := s.d.Apps.RedeemCode(context.Background(), s.gw(), s.site, s.code(t, s.site), appsTestState)
	require.NoError(t, err)
	return ref, token
}

// accessToken is an access token of user's CLI session cli in org, signed
// by the provider's key; edit changes its claims.
func (s appsStage) accessToken(t *testing.T, org, user, cli uuid.UUID, edit func(map[string]any)) string {
	t.Helper()
	now := time.Now().Unix()
	c := map[string]any{"iss": testIssuer, "sub": user.String(), "aud": []string{oauth.Audience}, "jti": cli.String(),
		"werbot_org": org.String(), "iat": now, "exp": now + 600}
	if edit != nil {
		edit(c)
	}
	tok, err := s.stage4.d.MCP.keys.SignJWT(c)
	require.NoError(t, err)
	return tok
}

// agentClaims makes claims those of run of agent.
func agentClaims(agent, run uuid.UUID) func(map[string]any) {
	return func(c map[string]any) {
		c["act"], c["werbot_run"] = map[string]any{"sub": oauth.AgentScopePrefix + agent.String()}, run.String()
	}
}

// A code redeems only on an instance of its resource's pool and
// organization; a refused one stays unspent.
func TestTunnelRedeemAppCode(t *testing.T) {
	s := newAppsStage(t)
	ctx := context.Background()
	code := s.code(t, s.site)
	for name, gw := range map[string]tunnel.Gateway{
		"another pool": {ID: s.f.OtherGatewayID, InstanceID: s.f.OtherInstanceID, OrgID: s.f.OrgID},
		"another org":  {ID: s.f.GatewayID, InstanceID: s.f.InstanceID, OrgID: dbtest.Org(t, s.pool)},
	} {
		_, _, err := s.d.Apps.RedeemCode(ctx, gw, s.site, code, appsTestState)
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
	}
	ref, token, err := s.d.Apps.RedeemCode(ctx, s.gw(), s.site, code, appsTestState)
	require.NoError(t, err)
	assert.NotEmpty(t, token)
	assert.Equal(t, s.site, ref.ResourceID)
	assert.Equal(t, "web:"+s.userSession.String(), ref.Binding)
	assert.True(t, ref.ExpiresAt.After(time.Now()))
}

// An access token of the pool's organization with a live CLI session opens
// an app session; an agent's needs its run active. Another organization's,
// an MCP token, a revoked CLI session or a paused run is refused.
func TestTunnelRedeemAccessToken(t *testing.T) {
	s := newAppsStage(t)
	ctx := context.Background()
	cli := s.certIdentity(t, s.f.MemberID).CLISessionID
	tok := s.accessToken(t, s.f.OrgID, s.f.MemberID, cli, nil)
	ref, err := s.d.Apps.RedeemToken(ctx, s.gw(), s.site, tok)
	require.NoError(t, err)
	assert.Equal(t, "cli:"+cli.String(), ref.Binding)
	assert.Equal(t, s.site, ref.ResourceID)

	agent, run := s.run(t, s.f.MemberID, "a1", 10)
	ref, err = s.d.Apps.RedeemToken(ctx, s.gw(), s.site, s.accessToken(t, s.f.OrgID, s.f.MemberID, cli, agentClaims(agent, run)))
	require.NoError(t, err)
	var linked uuid.UUID
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT agent_run_id FROM app_session WHERE id = $1", ref.ID).Scan(&linked))
	assert.Equal(t, run, linked)

	other := s.certIdentity(t, s.f.MemberID).CLISessionID
	s.exec(t, "UPDATE cli_session SET revoked_at = now() WHERE id = $1", other)
	paused := s.certIdentity(t, s.f.MemberID).CLISessionID
	pausedAgent, pausedRun := s.run(t, s.f.MemberID, "a2", 10)
	s.exec(t, "UPDATE agent_run SET status = 'paused' WHERE id = $1", pausedRun)
	refused := map[string]string{
		"another org": s.accessToken(t, dbtest.Org(t, s.pool), s.f.MemberID, cli, nil),
		"mcp token":   s.accessToken(t, s.f.OrgID, s.f.MemberID, cli, func(c map[string]any) { c["aud"] = []string{testIssuer + "/mcp"} }),
		"revoked cli": s.accessToken(t, s.f.OrgID, s.f.MemberID, other, nil),
		"paused run":  s.accessToken(t, s.f.OrgID, s.f.MemberID, paused, agentClaims(pausedAgent, pausedRun)),
		"another run": s.accessToken(t, s.f.OrgID, s.f.MemberID, paused, agentClaims(pausedAgent, run)),
	}
	for name, raw := range refused {
		_, err := s.d.Apps.RedeemToken(ctx, s.gw(), s.site, raw)
		require.Error(t, err, name)
		assert.NotEqual(t, connect.CodeInternal, connect.CodeOf(apperr.ToConnect(err)), "%s: a refusal, never a failure", name)
		assert.NotContains(t, err.Error(), raw, name)
	}
}

// Check answers the member of an app session with login and teams, its
// binding and, for an agent's, its run; another pool's is NotFound.
func TestTunnelCheckAppSession(t *testing.T) {
	s := newAppsStage(t)
	ctx := context.Background()
	team := dbtest.Team(t, s.pool, s.f.OrgID, s.f.MemberID)
	ref, token := s.login(t)
	hash := sha256.Sum256([]byte(token))
	got, err := s.d.Apps.Check(ctx, s.gw(), hash)
	require.NoError(t, err)
	assert.Equal(t, ref.ID, got.ID)
	assert.Equal(t, s.f.MemberID, got.User.ID)
	assert.NotEmpty(t, got.User.Login)
	assert.Equal(t, []uuid.UUID{team}, got.User.TeamIDs)
	assert.Equal(t, "web:"+s.userSession.String(), got.Binding)
	assert.Nil(t, got.User.Agent)

	_, err = s.d.Apps.Check(ctx, tunnel.Gateway{ID: s.f.OtherGatewayID, InstanceID: s.f.OtherInstanceID, OrgID: s.f.OrgID}, hash)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another pool")

	cli := s.certIdentity(t, s.f.MemberID).CLISessionID
	agent, run := s.run(t, s.f.MemberID, "a1", 10)
	raw := s.accessToken(t, s.f.OrgID, s.f.MemberID, cli, agentClaims(agent, run))
	_, err = s.d.Apps.RedeemToken(ctx, s.gw(), s.site, raw)
	require.NoError(t, err)
	got, err = s.d.Apps.Check(ctx, s.gw(), sha256.Sum256([]byte(raw)))
	require.NoError(t, err)
	require.NotNil(t, got.User.Agent)
	assert.Equal(t, run, got.User.Agent.RunID)
	assert.Equal(t, agent, got.User.Agent.AgentID)
	s.exec(t, "UPDATE agent_run SET status = 'paused' WHERE id = $1", run)
	_, err = s.d.Apps.Check(ctx, s.gw(), sha256.Sum256([]byte(raw)))
	require.Error(t, err, "a paused run")
}

// The pool's certificate, key and domain go to its instances with the web
// URL; a pool without one is FailedPrecondition.
func TestTunnelGetGatewayTLSCert(t *testing.T) {
	s := newAppsStage(t)
	certPEM, keyPEM, domain, err := s.d.Apps.TLS(context.Background(), s.gw())
	require.NoError(t, err)
	assert.Equal(t, testAppsDomain, domain)
	assert.Equal(t, appsWebURL, s.d.WebURL)
	_, err = tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err, "the certificate and its key")
	assert.Equal(t, s.key, keyPEM)
	_, _, _, err = s.d.Apps.TLS(context.Background(), tunnel.Gateway{ID: s.f.OtherGatewayID, InstanceID: s.f.OtherInstanceID, OrgID: s.f.OrgID})
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
}

// httpStart is an https session of user on the site linked to app session app.
func (s appsStage) httpStart(user, app uuid.UUID) tunnel.SessionStart {
	return tunnel.SessionStart{OrgID: s.f.OrgID, GatewayID: s.f.GatewayID, InstanceID: s.f.InstanceID, UserID: user, ResourceID: s.site,
		ClientIP: netip.MustParseAddr("203.0.113.7"), Kind: "http", Front: "https", Transport: "internal", Target: "grafana", AppSessionID: &app}
}

// StartSession links an https session to its live app session; another
// user's is PermissionDenied.
func TestStartSessionAppSession(t *testing.T) {
	s := newAppsStage(t)
	ctx := context.Background()
	ref, _ := s.login(t)
	_, err := s.d.Sessions.Start(ctx, s.httpStart(s.f.OtherMemberID, ref.ID))
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	id, err := s.d.Sessions.Start(ctx, s.httpStart(s.f.MemberID, ref.ID))
	require.NoError(t, err)
	var linked uuid.UUID
	var front string
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT app_session_id, front FROM session WHERE id = $1", id).Scan(&linked, &front))
	assert.Equal(t, ref.ID, linked)
	assert.Equal(t, "https", front)
}
