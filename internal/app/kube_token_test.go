package app

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
	"github.com/werbot/werbot/internal/mcpserver"
)

// tokenType is a type of session.TokenTypes that no build serves yet: here a
// fake serves it, whose application answers with the login of its session.
const tokenType = "docker"

type tokenConnector struct{}

func (tokenConnector) Type() string                { return tokenType }
func (tokenConnector) Kinds() []gateway.Kind       { return []gateway.Kind{gateway.KindHTTP} }
func (tokenConnector) AcceptsBearerAppToken() bool { return true }

func (tokenConnector) Serve(ctx context.Context, _ *gateway.Session) error {
	<-ctx.Done()
	return nil
}

func (tokenConnector) Handler(_ context.Context, s *gateway.Session) (http.Handler, error) {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "the token reached the application", http.StatusTeapot)
			return
		}
		_, _ = io.WriteString(w, s.User.Login)
	}), nil
}

func init() {
	connector.Register(connector.Type{Name: tokenType, Category: connector.CategoryContainers, Level: "L2",
		NewConfig: func() proto.Message { return &emptypb.Empty{} }, Validate: func(proto.Message) error { return nil },
		Actions: []string{tokenType + ".connect"}, Kinds: []connector.Kind{connector.KindHTTP}})
	gateway.RegisterConnector(tokenConnector{})
}

// tokenStack is an appsStack with the token resource "hub" bound to alice, her
// CLI profile and AppService as that profile calls it.
type tokenStack struct {
	*appsStack
	hub     uuid.UUID
	profile *clientauth.Profile
	cli     werbotv1connect.AppServiceClient
}

func startTokens(t *testing.T) *tokenStack {
	t.Helper()
	s := &tokenStack{appsStack: startApps(t)}
	s.hub = s.createResource(t, s.gatewayID, "hub", tokenType, &emptypb.Empty{}, "", true)
	_, s.profile = s.cliLogin(t, false)
	s.cli = werbotv1connect.NewAppServiceClient(s.profile.HTTPClient(), s.url)
	return s
}

// openToken is OpenAppToken of c for resource id.
func openToken(c werbotv1connect.AppServiceClient, id uuid.UUID) (*werbotv1.OpenAppTokenResponse, error) {
	res, err := c.OpenAppToken(context.Background(), connect.NewRequest(&werbotv1.OpenAppTokenRequest{ResourceId: id.String()}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// token is a token of c for hub.
func (s *tokenStack) token(t *testing.T, c werbotv1connect.AppServiceClient) string {
	t.Helper()
	m, err := openToken(c, s.hub)
	require.NoError(t, err)
	require.Equal(t, "https://hub."+e2eAppsDomain, m.GetUrl())
	return m.GetToken()
}

// call is a request to hub through the https front with header name: value.
func (s *tokenStack) call(t *testing.T, name, value string) reply {
	t.Helper()
	return do(t, s.browser(t, 0, nil), http.MethodGet, "https://hub."+e2eAppsDomain+"/version",
		http.Header{name: {value}, "Accept": {"application/json"}})
}

func (s *tokenStack) bearer(t *testing.T, token string) reply {
	t.Helper()
	return s.call(t, "Authorization", "Bearer "+token)
}

// ready waits until the front serves hub for token: the resource and its
// binding have reached the snapshot.
func (s *tokenStack) ready(t *testing.T, token string) {
	t.Helper()
	require.Eventually(t, func() bool { return s.bearer(t, token).StatusCode == http.StatusOK }, settle, 50*time.Millisecond)
}

// The front takes the token of OpenAppToken as a bearer token, opens a session
// of the caller with it and keeps it from the application; no other value opens
// one. Once the CLI session it came from is revoked, it gets 401 within CheckTTL.
func TestGatewayAcceptsAppToken(t *testing.T) {
	s := startTokens(t)
	token := s.token(t, s.cli)
	s.ready(t, token)
	assert.Equal(t, "alice", s.bearer(t, token).Body)
	assert.Equal(t, 1, s.count(t, `SELECT count(*) FROM session s JOIN app_session a ON a.id = s.app_session_id
		WHERE s.resource_id = $1 AND s.kind = 'http' AND s.front = 'https' AND a.cli_session_id IS NOT NULL`, s.hub), "one session for the token")

	access, err := s.profile.Token(context.Background())
	require.NoError(t, err)
	for why, value := range map[string]string{"an unknown token": uuid.NewString(), "the access token of the CLI": access} {
		assert.Equal(t, http.StatusUnauthorized, s.bearer(t, value).StatusCode, why)
	}
	other := s.createResource(t, s.gatewayID, "other", tokenType, &emptypb.Empty{}, "", true)
	m, err := openToken(s.cli, other)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, s.bearer(t, m.GetToken()).StatusCode, "the token of another resource")

	br := s.stack.browser(t)
	list, err := br.sessions.ListCLISessions(context.Background(), connect.NewRequest(&werbotv1.ListCLISessionsRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetSessions(), 1)
	_, err = br.sessions.RevokeCLISession(context.Background(), connect.NewRequest(&werbotv1.RevokeCLISessionRequest{
		Id: list.Msg.GetSessions()[0].GetId()}))
	require.NoError(t, err)
	revoked := time.Now()
	require.Eventually(t, func() bool { return s.bearer(t, token).StatusCode == http.StatusUnauthorized },
		httpsfront.CheckTTL+5*time.Second, 250*time.Millisecond, "the revoked token within CheckTTL")
	assert.LessOrEqual(t, time.Since(revoked), httpsfront.CheckTTL+time.Second)
}

// A lock on a CLI session ends the http sessions of its tokens at once, of an
// app token and of its access token (Werbot-Token), refuses both after that and
// gets it no new token; the browser session of the same user goes on.
func TestCLISessionLockEndsAppSession(t *testing.T) {
	s := startTokens(t)
	locked, browser := s.token(t, s.cli), s.token(t, s.apps)
	s.ready(t, locked)
	s.ready(t, browser)
	access, err := s.profile.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, s.call(t, httpsfront.TokenHeader, access).StatusCode, "positive control: the access token")
	var cli uuid.UUID
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT DISTINCT cli_session_id FROM app_session WHERE cli_session_id IS NOT NULL").Scan(&cli))

	_, called := lock(t, signIn(t, s.url, "alice@example.com"), "cli_session", cli)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var ended int
		require.NoError(c, s.pool.QueryRow(context.Background(), `SELECT count(*) FROM session s JOIN app_session a ON a.id = s.app_session_id
			WHERE a.cli_session_id = $1 AND s.end_reason = 'access_revoked' AND s.ended_at <= $2`, cli, called.Add(5*time.Second)).Scan(&ended))
		assert.Equal(c, 2, ended)
	}, settle, 50*time.Millisecond)
	assert.Equal(t, http.StatusForbidden, s.bearer(t, locked).StatusCode, "the token of the locked CLI session")
	assert.Equal(t, http.StatusForbidden, s.call(t, httpsfront.TokenHeader, access).StatusCode, "its access token")
	assert.Equal(t, http.StatusOK, s.bearer(t, browser).StatusCode, "the token of the browser session")
	assert.Equal(t, 1, s.count(t, "SELECT count(*) FROM session WHERE resource_id = $1 AND ended_at IS NULL", s.hub))

	issued := func() int {
		t.Helper()
		return s.count(t, "SELECT (SELECT count(*) FROM app_session) + (SELECT count(*) FROM audit_event WHERE action = 'app.open')")
	}
	before := issued()
	_, err = openToken(s.cli, s.hub)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a new token of the locked CLI session")
	assert.Equal(t, before, issued(), "nothing is issued")
	s.token(t, s.apps)
	assert.Equal(t, before+2, issued(), "the browser session gets one")
}

// Under an MFA rule OpenAppToken and the front read the same factor, the one
// recorded for the credential itself: a step-up of the browser session does not
// count for the CLI session, its own does, and an old one counts for neither.
func TestOpenAppTokenMFA(t *testing.T) {
	s := startTokens(t)
	ctx := context.Background()
	token := s.token(t, s.cli)
	s.ready(t, token) // positive control: no rule
	web := newMFAClients(s.web, s.url)
	secret := enrollTOTP(t, web)
	_, err := s.api.pol.CreateMFARule(ctx, connect.NewRequest(&werbotv1.CreateMFARuleRequest{
		Name: "hub-mfa", Subjects: &werbotv1.Subjects{AllUsers: true}, MaxAge: durationpb.New(time.Minute), Strength: "any",
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{s.hub.String()}}}))
	require.NoError(t, err)
	needsMFA := func(why string) {
		t.Helper()
		before := s.count(t, "SELECT count(*) FROM app_session")
		_, err := openToken(s.cli, s.hub)
		assertDenied(t, err, "mfa required", why)
		assert.Equal(t, before, s.count(t, "SELECT count(*) FROM app_session"), why)
		assert.Eventually(t, func() bool { return s.bearer(t, token).StatusCode == http.StatusForbidden }, settle, 50*time.Millisecond, "%s: the front", why)
	}

	needsMFA("no factor of the CLI session")
	stepUp(t, web, totpAt(t, secret, 0))
	s.token(t, s.apps) // positive control: the browser session has a factor now
	needsMFA("the factor of the browser session")
	stepUp(t, newMFAClients(s.profile.HTTPClient(), s.url), totpAt(t, secret, 30*time.Second))
	assert.Equal(t, http.StatusOK, s.bearer(t, s.token(t, s.cli)).StatusCode, "after the step-up of the CLI session")
	_, err = s.pool.Exec(ctx, "UPDATE mfa_verification SET verified_at = now() - interval '2 minutes'")
	require.NoError(t, err)
	needsMFA("an old factor")
}

// cluster is a kubernetes resource "prod" bound to alice; its address is a
// closed loopback port.
func (s *stack) cluster(t *testing.T) uuid.UUID {
	t.Helper()
	return s.createResource(t, s.gatewayID, "prod", "kubernetes",
		&kubernetesv1.Config{Mode: "kubeconfig", Server: "https://" + freeAddr(t)}, "", true)
}

// The agent of a person who reaches a cluster and hub reaches neither: its
// token gets no app token, and as Werbot-Token it opens no session.
func TestAgentCannotReachCluster(t *testing.T) {
	s := startTokens(t)
	prod := s.cluster(t)
	s.ready(t, s.token(t, s.cli))
	m, err := openToken(s.cli, prod)
	require.NoError(t, err, "positive control: the sponsor")
	assert.Equal(t, "https://prod."+e2eAppsDomain, m.GetUrl())
	access, err := s.profile.Token(context.Background())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, s.call(t, httpsfront.TokenHeader, access).StatusCode, "positive control: the sponsor's access token")

	r := &agentRig{base: s.url, token: access}
	run := r.runToken(t, "e2e")
	agent := werbotv1connect.NewAppServiceClient(&http.Client{Transport: headerTransport{"Authorization", "Bearer " + run}}, s.url)
	before := s.count(t, "SELECT count(*) FROM app_session")
	for _, id := range []uuid.UUID{prod, s.hub} {
		_, err = openToken(agent, id)
		assertDenied(t, err, "not allowed for agent tokens", "a run token")
	}
	assert.Equal(t, before, s.count(t, "SELECT count(*) FROM app_session"))
	assert.Equal(t, http.StatusForbidden, s.call(t, httpsfront.TokenHeader, run).StatusCode, "the run token on the front")
	assert.Zero(t, s.count(t, "SELECT count(*) FROM session WHERE agent_run_id IS NOT NULL"))
}

// An agent's tools do not offer a cluster its sponsor reaches: list_resources
// leaves it out and http_request does not know it.
func TestAgentToolsHideClusters(t *testing.T) {
	s, _, p := agentStack(t)
	prod := s.cluster(t)
	person, err := werbotv1connect.NewResourceServiceClient(p.HTTPClient(), s.url).ListAccessibleResources(context.Background(),
		connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
	require.NoError(t, err)
	require.Len(t, person.Msg.GetResources(), 2, "positive control: the person sees srv and prod")

	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})
	listed := toolText(m.call(t, "list_resources", map[string]any{}))
	assert.Contains(t, listed, "srv")
	assert.NotContains(t, listed, "prod")
	res := m.call(t, "http_request", map[string]any{"resource": "prod", "method": "GET", "path": "/version"})
	assert.True(t, res.IsError)
	assert.Equal(t, "resource prod not found", toolText(res))
	assert.Zero(t, s.count(t, "SELECT count(*) FROM session WHERE resource_id = $1", prod))
}
