package app

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"connectrpc.com/connect"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tunnel"
)

const testIssuer = "https://werbot.test"

// mcpStage is a seeded stage-4 stack whose tunnel adapters issue mcp
// credentials: oauth resources behind as, assertions signed by key (the
// provider's JWKS at keys).
type mcpStage struct {
	agentStage
	as   *mcptest.AuthServer
	up   *credential.Upstream
	keys string
}

func newMCPStage(t *testing.T) mcpStage {
	t.Helper()
	s := newStage4(t, slog.New(slog.DiscardHandler))
	require.NoError(t, oauth.EnsureSigningKey(context.Background(), s.pool, s.d.Box))
	keys, err := oauth.LoadKeys(context.Background(), s.pool, s.d.Box, nil)
	require.NoError(t, err)
	as := mcptest.NewAuthServer(t)
	as.Set(func(c *mcptest.AuthConfig) { c.RedirectURIs = []string{testIssuer + "/api/mcp-upstream/callback"} })
	up := credential.NewUpstream(s.d.Credential, mcpUpstreams{s.d.Inventory}, everyResource{s.pool},
		credential.UpstreamConfig{PublicURL: testIssuer, WebURL: testIssuer, HTTPClient: as.Client()})
	s.d.MCP = mcpCreds{up: up, keys: keys, issuer: testIssuer}
	p, err := oauth.New(s.pool, keys, s.d.Identity, nil, oauth.Config{Issuer: testIssuer, WebURL: testIssuer})
	require.NoError(t, err)
	srv := httptest.NewServer(p.Handler())
	t.Cleanup(srv.Close)
	return mcpStage{agentStage: agentStage{stage4: s, f: dbtest.Seed(t, s.pool), d: newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler))},
		as: as, up: up, keys: srv.URL + "/oauth/keys"}
}

// everyResource lets every member connect to every resource of the organization.
type everyResource struct{ pool *pgxpool.Pool }

func (e everyResource) AccessibleResources(ctx context.Context, orgID, _ uuid.UUID, _ netip.Addr, _ time.Time) ([]uuid.UUID, error) {
	rows, err := e.pool.Query(ctx, "SELECT id FROM resource WHERE org_id = $1", orgID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// mcpRes creates an mcp resource of the fixture pool at the server's url,
// bound to both members.
func (s mcpStage) mcpRes(t *testing.T, mode string, edit ...func(*mcpv1.Config)) uuid.UUID {
	t.Helper()
	cfg := &mcpv1.Config{Url: s.as.ResourceURL(), AuthMode: mode}
	if mode == "oauth" {
		cfg.OauthClientId = "werbot"
	}
	for _, e := range edit {
		e(cfg)
	}
	id := s.mcpResource(context.Background(), t, s.f.OrgID, "m"+uuid.NewString()[:8], &s.f.GatewayID, cfg).ID
	for _, u := range []uuid.UUID{s.f.MemberID, s.f.OtherMemberID} {
		s.bindUser(t, u, id)
	}
	return id
}

// bindUser binds user to resource and returns the binding.
func (s mcpStage) bindUser(t *testing.T, user, resource uuid.UUID) string {
	t.Helper()
	owner := principal.With(context.Background(), principal.Principal{UserID: s.f.OwnerID, OrgID: s.f.OrgID, Role: "owner"})
	return s.bind(owner, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: user.String(), ResourceId: resource.String()})
}

// connectUser runs the upstream authorization of user for resource.
func (s mcpStage) connectUser(t *testing.T, user, resource uuid.UUID) {
	t.Helper()
	p := principal.Principal{UserID: user, OrgID: s.f.OrgID, Role: "member", SessionID: uuid.New()}
	u, err := s.up.Connect(principal.With(context.Background(), p), p, resource)
	require.NoError(t, err)
	c := *s.as.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Get(u)
	require.NoError(t, err)
	_ = res.Body.Close()
	loc, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodGet, testIssuer+"/api/mcp-upstream/callback?"+loc.RawQuery, nil)
	w := httptest.NewRecorder()
	s.up.CallbackHandler().ServeHTTP(w, r.WithContext(principal.With(r.Context(), p)))
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
}

// token is user's current access token for resource.
func (s mcpStage) token(t *testing.T, user, resource uuid.UUID) []byte {
	t.Helper()
	tok, _, err := s.up.AccessToken(context.Background(), s.f.OrgID, user, resource, false)
	require.NoError(t, err)
	return []byte(tok)
}

func (s mcpStage) reveal(user, resource uuid.UUID, run *uuid.UUID) (tunnel.Secret, error) {
	return s.d.Credentials.Reveal(context.Background(), tunnel.SessionStart{OrgID: s.f.OrgID, GatewayID: s.f.GatewayID,
		InstanceID: s.f.InstanceID, UserID: user, ResourceID: resource, ClientIP: netip.MustParseAddr("10.0.0.1"),
		Kind: "stream", AgentRunID: run}, "mcp")
}

// claims verifies an assertion with the provider's JWKS and returns its claims.
func (s mcpStage) claims(t *testing.T, assertion []byte) map[string]any {
	t.Helper()
	res, err := http.Get(s.keys) //nolint:noctx // loopback test server
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	var set jose.JSONWebKeySet
	require.NoError(t, json.NewDecoder(res.Body).Decode(&set))
	jws, err := jose.ParseSigned(string(assertion), []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	assert.Equal(t, "JWT", jws.Signatures[0].Header.ExtraHeaders[jose.HeaderType])
	keys := set.Key(jws.Signatures[0].Header.KeyID)
	require.Len(t, keys, 1)
	payload, err := jws.Verify(keys[0])
	require.NoError(t, err)
	var c map[string]any
	require.NoError(t, json.Unmarshal(payload, &c))
	return c
}

// An mcp session gets its upstream credential: none nothing, headers the
// stored JSON, oauth the member's access token (an agent its sponsor's); an
// oauth resource the member has not connected is FailedPrecondition.
func TestStartSessionMCPCredentials(t *testing.T) {
	s := newMCPStage(t)
	none := s.mcpRes(t, "none")
	sec, err := s.reveal(s.f.MemberID, none, nil)
	require.NoError(t, err)
	assert.Equal(t, tunnel.Secret{}, sec)

	headers := s.mcpRes(t, "headers")
	pairs := []byte(`{"X-Api-Key":"hdr-marker"}`)
	require.NoError(t, s.stage4.d.Credential.Set(context.Background(), s.f.OrgID, headers, credential.SlotPrimary, connector.CredentialHeaders, pairs))
	sec, err = s.reveal(s.f.MemberID, headers, nil)
	require.NoError(t, err)
	assert.Equal(t, "headers", sec.Kind)
	if !bytes.Equal(sec.Value, pairs) {
		t.Fatal("the headers credential was not returned")
	}

	jira := s.mcpRes(t, "oauth")
	_, err = s.reveal(s.f.MemberID, jira, nil)
	wantConnect(t, err, connect.CodeFailedPrecondition, "mcp upstream not connected")
	s.connectUser(t, s.f.MemberID, jira)
	sec, err = s.reveal(s.f.MemberID, jira, nil)
	require.NoError(t, err)
	assert.Equal(t, "bearer", sec.Kind)
	if !bytes.Equal(sec.Value, s.token(t, s.f.MemberID, jira)) {
		t.Fatal("the member's access token was not returned")
	}
	_, err = s.reveal(s.f.OtherMemberID, jira, nil)
	wantConnect(t, err, connect.CodeFailedPrecondition, "mcp upstream not connected")

	_, run := s.run(t, s.f.MemberID, "a1", 10)
	sec, err = s.reveal(s.f.MemberID, jira, &run)
	require.NoError(t, err)
	if sec.Kind != "bearer" || !bytes.Equal(sec.Value, s.token(t, s.f.MemberID, jira)) {
		t.Fatal("an agent did not get its sponsor's access token")
	}
	_, err = s.reveal(s.f.OtherMemberID, s.mcpRes(t, "assertion"), &run)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a run is used only with its own sponsor")
}

// An assertion is an ES256 JWT of the provider's key: iss, sub, email, aud
// (assertion_audience, else the url), a 900 s lifetime, a jti; agent and run
// only for an agent's session.
func TestStartSessionMCPAssertion(t *testing.T) {
	s := newMCPStage(t)
	plain := s.mcpRes(t, "assertion")
	aud := s.mcpRes(t, "assertion", func(c *mcpv1.Config) { c.AssertionAudience = "urn:jira" })
	var email string
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT email FROM users WHERE id = $1", s.f.MemberID).Scan(&email))

	sec, err := s.reveal(s.f.MemberID, plain, nil)
	require.NoError(t, err)
	assert.Equal(t, "assertion", sec.Kind)
	c := s.claims(t, sec.Value)
	assert.Equal(t, testIssuer, c["iss"])
	assert.Equal(t, s.f.MemberID.String(), c["sub"])
	assert.Equal(t, email, c["email"])
	assert.Equal(t, s.as.ResourceURL(), c["aud"])
	assert.Equal(t, float64(900), c["exp"].(float64)-c["iat"].(float64))
	assert.Equal(t, c["iat"], c["nbf"])
	assert.InDelta(t, float64(time.Now().Unix()), c["iat"], 5)
	jti, err := uuid.Parse(c["jti"].(string))
	require.NoError(t, err)
	assert.Equal(t, uuid.Version(7), jti.Version())
	assert.NotContains(t, c, "agent")
	assert.NotContains(t, c, "run")

	agent, run := s.run(t, s.f.MemberID, "a1", 10)
	sec, err = s.reveal(s.f.MemberID, aud, &run)
	require.NoError(t, err)
	c = s.claims(t, sec.Value)
	assert.Equal(t, "urn:jira", c["aud"])
	assert.Equal(t, s.f.MemberID.String(), c["sub"], "an agent asserts its sponsor")
	assert.Equal(t, agent.String(), c["agent"])
	assert.Equal(t, run.String(), c["run"])
}

// The oauth_client_secret of an mcp resource never reaches a gateway: an
// oauth session gets the member's token, a headers session whose stored
// credential is the client secret is refused, a none session gets nothing.
func TestStartSessionMCPNeverRevealsClientSecret(t *testing.T) {
	s := newMCPStage(t)
	clientSecret := []byte("client-secret-marker")
	jira := s.mcpRes(t, "oauth")
	require.NoError(t, s.stage4.d.Credential.Set(context.Background(), s.f.OrgID, jira, credential.SlotPrimary, connector.CredentialOAuthClientSecret, clientSecret))
	s.connectUser(t, s.f.MemberID, jira)
	sec, err := s.reveal(s.f.MemberID, jira, nil)
	require.NoError(t, err)
	assert.Equal(t, "bearer", sec.Kind)
	if bytes.Contains(sec.Value, clientSecret) {
		t.Fatal("the client secret reached the gateway")
	}

	for _, mode := range []string{"headers", "none"} {
		id := s.mcpRes(t, mode)
		require.NoError(t, s.stage4.d.Credential.Set(context.Background(), s.f.OrgID, id, credential.SlotPrimary, connector.CredentialOAuthClientSecret, clientSecret))
		sec, err := s.reveal(s.f.MemberID, id, nil)
		if mode == "headers" {
			wantConnect(t, err, connect.CodePermissionDenied, "credential not served to gateways")
		} else {
			require.NoError(t, err)
		}
		if bytes.Contains(sec.Value, clientSecret) || sec.Kind != "" {
			t.Fatal("the client secret reached the gateway")
		}
	}
}
