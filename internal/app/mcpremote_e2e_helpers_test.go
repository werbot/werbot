package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/config"
)

// mcpRedirect is the loopback redirect of the test MCP client; nothing
// listens there: the browser reads the code from the redirect URL.
const mcpRedirect = "http://127.0.0.1:5555/cb"

// remoteReplica is a second werbot server on the stack's database whose
// CIMD client trusts the document server doc: MCP clients use it while the
// gateway's tunnel stays on the stack's first replica.
type remoteReplica struct {
	url      string
	doc      *httptest.Server
	clientID string // doc's /cimd.json, client_name "claude-code"
}

// startRemoteReplica starts replica B and the client document server.
func (s *stack) startRemoteReplica(t *testing.T) *remoteReplica {
	t.Helper()
	r := &remoteReplica{}
	r.doc = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": r.clientID, "client_name": "claude-code",
			"redirect_uris": []string{mcpRedirect}, "token_endpoint_auth_method": "none",
			"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}})
	}))
	t.Cleanup(r.doc.Close)
	r.clientID = r.doc.URL + "/cimd.json"

	httpAddr, internal := freeAddr(t), freeAddr(t)
	cfg, err := config.Load(env(map[string]string{
		"WERBOT_DATABASE_URL": s.pool.Config().ConnString(), "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": "http://" + httpAddr,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(),
		"WERBOT_ENV": "development", "WERBOT_INTERNAL_ADDR": internal, "WERBOT_INTERNAL_URL": "https://" + internal,
	}))
	require.NoError(t, err)
	o := testServeOpts(t, cfg, s.pool)
	o.CIMDClient = r.doc.Client()
	o.CIMDClient.Timeout = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, slog.New(slog.DiscardHandler), s.pool, nil, fstest.MapFS{}, o) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(15 * time.Second):
			t.Error("replica B did not stop within 15s")
		}
	})
	r.url = cfg.PublicURL
	require.Eventually(t, func() bool {
		res, err := http.Get(r.url + "/healthz")
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, 10*time.Second, 20*time.Millisecond)
	return r
}

// remoteClient is an MCP client of replica B authorized as alice by OAuth
// (CIMD, PKCE, resource): its session and its token source.
type remoteClient struct {
	*mcpClient
	oauth *auth.AuthorizationCodeHandler
}

// connect authorizes a go-sdk client "claude-code" through alice's browser
// on r (consent with her cookie) and connects it to r's /mcp.
func (r *remoteReplica) connect(t *testing.T) *remoteClient {
	t.Helper()
	b := browserOn(t, r.url)
	h, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		ClientIDMetadataDocumentConfig: &auth.ClientIDMetadataDocumentConfig{URL: r.clientID},
		RedirectURL:                    mcpRedirect, RequestRefreshToken: true,
		AuthorizationCodeFetcher: func(_ context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			return b.consentTo(t, args.URL), nil
		},
	})
	require.NoError(t, err)
	tr := &mcp.StreamableClientTransport{Endpoint: r.url + mcpPath, DisableStandaloneSSE: true, OAuthHandler: h}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil).Connect(context.Background(), tr, nil)
	require.NoError(t, err)
	m := &mcpClient{cs: cs, done: make(chan error, 1)}
	m.done <- nil
	t.Cleanup(func() { m.close(t) })
	return &remoteClient{mcpClient: m, oauth: h}
}

// accessToken is the client's current access and refresh token.
func (c *remoteClient) accessToken(t *testing.T) (access, refresh string) {
	t.Helper()
	ts, err := c.oauth.TokenSource(context.Background())
	require.NoError(t, err)
	tok, err := ts.Token()
	require.NoError(t, err)
	return tok.AccessToken, tok.RefreshToken
}

// browserOn is alice signed in to the server at api.
func browserOn(t *testing.T, api string) browser {
	t.Helper()
	hc, _ := jarClient(t, http.DefaultTransport)
	_, err := werbotv1connect.NewAuthServiceClient(hc, api).Login(context.Background(),
		connect.NewRequest(&werbotv1.LoginRequest{Email: "alice@example.com", Password: ownerPassword}))
	require.NoError(t, err)
	return browser{hc: hc, consent: werbotv1connect.NewOAuthConsentServiceClient(hc, api),
		sessions: werbotv1connect.NewCLISessionServiceClient(hc, api)}
}

// consentTo opens the authorization URL, approves the request the consent
// page names, opens the callback and reads the code, state and iss of its
// redirect to the client.
func (b browser) consentTo(t *testing.T, authURL string) *auth.AuthorizationResult {
	t.Helper()
	noFollow := &http.Client{Jar: b.hc.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noFollow.Get(authURL) //nolint:noctx // test browser
	require.NoError(t, err)
	_ = res.Body.Close()
	loc, err := res.Location()
	require.NoError(t, err, "authorize answers %d", res.StatusCode)
	require.Equal(t, "/cli/authorize", loc.Path)
	ok, err := b.consent.ApproveAuthRequest(context.Background(), connect.NewRequest(&werbotv1.ApproveAuthRequestRequest{Id: loc.Query().Get("id")}))
	require.NoError(t, err)
	res, err = noFollow.Get(ok.Msg.GetRedirectUrl()) //nolint:noctx // test browser: the AS callback redirects to the client
	require.NoError(t, err)
	_ = res.Body.Close()
	back, err := res.Location()
	require.NoError(t, err, "callback answers %d", res.StatusCode)
	require.Equal(t, mcpRedirect, back.Scheme+"://"+back.Host+back.Path)
	q := back.Query()
	return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}
}

// mcpPost posts a tools/list request to /mcp of api through hc (which adds
// its own Bearer) and returns the status and WWW-Authenticate header.
func mcpPost(t *testing.T, hc *http.Client, api string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, api+mcpPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := hc.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	return res.StatusCode, res.Header.Get("WWW-Authenticate")
}

// bearerTransport sends every request with its Bearer token.
type bearerTransport string

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// assertExec asserts the status of out; a failure shows its message and
// stderr, which say why a call ended otherwise.
func assertExec(t *testing.T, want string, out mcpserver.ExecOutput, msg string) {
	t.Helper()
	assert.Equal(t, want, out.Status, "%s: message %q, stderr %q", msg, out.Message, out.Stderr)
}

// authorizeURL is an MCP authorization request of clientID on the AS at
// base for the resource publicURL/mcp (S256 of a fixed verifier).
func authorizeURL(base, publicURL, clientID string) string {
	sum := sha256.Sum256([]byte("verifier-0123456789-0123456789-0123456789"))
	return base + "/oauth/authorize?" + url.Values{"client_id": {clientID}, "response_type": {"code"}, "scope": {"mcp"},
		"redirect_uri": {mcpRedirect}, "state": {"st"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"}, "resource": {publicURL + mcpPath}}.Encode()
}
