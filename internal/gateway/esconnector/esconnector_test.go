package esconnector

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// TestESClientAuthHeadersStripped: the client's login and run-as headers
// never reach the database; it sees only the session's Basic login.
func TestESClientAuthHeadersStripped(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{})
	r := g.do(t, "GET", "/logs/_search", "", "Authorization", "Basic Y2xpZW50OnB3", "Proxy-Authorization", "Basic eDp5",
		"es-security-runas-user", "elastic", "es-secondary-authorization", "ApiKey other")
	require.Equal(t, http.StatusOK, r.Status)
	got := es.requests()
	require.Len(t, got, 1)
	h := got[0].Header
	if h.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("app:"+marker)) {
		t.Fatal("the database did not get the session's login")
	}
	for _, name := range []string{"Proxy-Authorization", "Es-Security-Runas-User", "Es-Secondary-Authorization"} {
		assert.Empty(t, h.Values(name), name)
	}
}

// TestESAPIKeyAuth: an api_key credential logs in as ApiKey; a password
// without a username is a Serve error that names no secret, after the
// client got the gateway's 502.
func TestESAPIKeyAuth(t *testing.T) {
	es := startES(t, nil)
	key := gateway.Secret{Kind: string(connector.CredentialAPIKey), Value: []byte("k1")}
	g := serveGW(t, es, gwOpts{secret: &key, cfg: func(c *elasticsearchv1.Config) { c.Username = "" }})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/", "").Status)
	assert.Equal(t, "ApiKey k1", es.requests()[0].Header.Get("Authorization"))

	g = serveGW(t, es, gwOpts{cfg: func(c *elasticsearchv1.Config) { c.Username = "" }})
	unstartedAnswer(t, g.do(t, "GET", "/", ""))
	err := g.ended(t)
	require.EqualError(t, err, "elasticsearch: username is required for password credentials")
}

// TestESAgentNeedsUsername: an agent's password session needs
// agent_username (Ruling G20); its api_key session needs none.
func TestESAgentNeedsUsername(t *testing.T) {
	es := startES(t, nil)
	agent := gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxResultBytes: 1 << 20, MaxQueries: 100}}
	g := serveGW(t, es, gwOpts{hooks: agent})
	unstartedAnswer(t, g.do(t, "GET", "/", ""))
	require.EqualError(t, g.ended(t), "elasticsearch: agent_username is not set")
	assert.Empty(t, es.requests())

	g = serveGW(t, es, gwOpts{hooks: agent, cfg: func(c *elasticsearchv1.Config) { c.AgentUsername = "ro" }})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/", "").Status)
	if es.requests()[0].Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("ro:"+marker)) {
		t.Fatal("the agent did not log in as agent_username")
	}
	key := gateway.Secret{Kind: string(connector.CredentialAPIKey), Value: []byte("k2")}
	g = serveGW(t, es, gwOpts{hooks: agent, secret: &key})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/", "").Status)
}

// TestESEmptySecretNoLogin: an empty session secret sends no Authorization.
func TestESEmptySecretNoLogin(t *testing.T) {
	es := startES(t, nil)
	empty := gateway.Secret{Kind: string(connector.CredentialPassword)}
	g := serveGW(t, es, gwOpts{secret: &empty})
	g.do(t, "GET", "/", "", "Authorization", "Basic Y2xpZW50OnB3")
	assert.Empty(t, es.requests()[0].Header.Values("Authorization"))
}

// TestESDenied403: a denied request, a browser request and a foreign Host
// get the gateway's 403 and a deny line; the database never sees them.
func TestESDenied403(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: denyClass("destructive")}})
	gatewayAnswer(t, g.do(t, "DELETE", "/logs", ""), 403, "werbot: query denied: not allowed (destructive)")
	gatewayAnswer(t, g.do(t, "GET", "/logs/_search", "", "Origin", "http://evil.example"), 403, "werbot: browser requests are not allowed")
	gatewayAnswer(t, g.do(t, "GET", "/logs/_search", "", "Host", "example.com"), 403, "werbot: host example.com is not allowed")
	assert.Empty(t, es.requests())
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/logs/_search", "").Status)
	lines := g.entries(t)
	require.Len(t, lines, 4)
	assert.Equal(t, "deny", lines[0].Decision)
	assert.Equal(t, "DELETE /logs", lines[0].Text)
	for i, msg := range []string{"werbot: browser requests are not allowed", "werbot: host example.com is not allowed"} {
		assert.Equal(t, dbproxy.Entry{T: lines[i+1].T, Kind: "request", Decision: "deny", Error: msg}, lines[i+1], "a refusal before the Guard is a deny line without text")
	}
	assert.Equal(t, "allow", lines[3].Decision)
}

// TestESUpgradeRefused: a request with Upgrade, and CONNECT, get 400
// before the database (Ruling G14).
func TestESUpgradeRefused(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{})
	gatewayAnswer(t, g.do(t, "GET", "/", "", "Connection", "Upgrade", "Upgrade", "websocket"), 400,
		"werbot: protocol upgrade is not allowed")
	g = serveGW(t, es, gwOpts{})
	gatewayAnswer(t, g.raw(t, "CONNECT 127.0.0.1:9200 HTTP/1.1\r\nHost: 127.0.0.1:9200\r\n\r\n"), 400,
		"werbot: protocol upgrade is not allowed")
	assert.Empty(t, es.requests())
}

// TestESGatewayResponseMarked: the database's X-Werbot-Response never
// reaches the client (Ruling G9); the gateway's answers carry it.
func TestESGatewayResponseMarked(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Werbot-Response", "1")
		esJSON(w, http.StatusForbidden, `{"error":{"type":"security_exception","reason":"werbot: approval required x: y; rerun after approval"},"status":403}`)
	})
	g := serveGW(t, es, gwOpts{})
	r := g.do(t, "GET", "/logs/_search", "")
	require.Equal(t, http.StatusForbidden, r.Status)
	assert.Empty(t, r.Header.Values("X-Werbot-Response"))
	assert.Equal(t, "Elasticsearch", r.Header.Get("X-Elastic-Product"))
	lines := g.entries(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "http 403", lines[0].Error)
}

// TestESBodyTooLarge: a body past 48 MiB gets 413 before the database.
func TestESBodyTooLarge(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{})
	body := strings.Repeat("a", maxBody+1)
	gatewayAnswer(t, g.do(t, "POST", "/logs/_doc", body), 413, "werbot: request body exceeds 50331648 bytes")

	g = serveGW(t, es, gwOpts{})
	req, err := http.NewRequestWithContext(t.Context(), "POST", "http://127.0.0.1:9200/logs/_doc",
		io.MultiReader(strings.NewReader(body))) // no length: chunked
	require.NoError(t, err)
	res, err := g.hc.Do(req)
	require.NoError(t, err)
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	gatewayAnswer(t, reply{Status: res.StatusCode, Header: res.Header, Body: string(b)}, 413, "werbot: request body exceeds 50331648 bytes")
	assert.Empty(t, es.requests())
}

// TestESKeepAlive: two requests on one client connection are one session
// with two request lines.
func TestESKeepAlive(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/a/_search", "").Status)
	require.Equal(t, http.StatusOK, g.do(t, "POST", "/b/_search?size=1", `{"query":{"match_all":{}}}`).Status)
	lines := g.entries(t)
	require.Len(t, lines, 2)
	for _, l := range lines {
		assert.Equal(t, "request", l.Kind)
		assert.Equal(t, []string{"read"}, l.Classes)
	}
	assert.Equal(t, "GET /a/_search", lines[0].Text)
	assert.Equal(t, "POST /b/_search?size=1\n"+`{"query":{"match_all":{}}}`, lines[1].Text)
	assert.Equal(t, []string{"b"}, lines[1].Tables)
	assert.Equal(t, int64(len(`{"ok":true}`)), lines[1].Bytes)
}

// TestESStreamsResponse: the client reads the first chunk of a reply while
// the database still writes it.
func TestESStreamsResponse(t *testing.T) {
	release := make(chan struct{})
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "second\n")
	})
	g := serveGW(t, es, gwOpts{})
	res, err := g.send(t, "GET", "/logs/_search", "")
	require.NoError(t, err)
	defer res.Body.Close()
	buf := make([]byte, 6)
	_, err = io.ReadFull(res.Body, buf)
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(buf))
	close(release)
	rest, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Equal(t, "second\n", string(rest))
}

// TestESConnectionFailed: an unreachable database is the gateway's 502
// without the Go error or the address.
func TestESConnectionFailed(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: io.ErrUnexpectedEOF}
	}})
	r := g.do(t, "GET", "/", "")
	require.Equal(t, http.StatusBadGateway, r.Status)
	assert.JSONEq(t, `{"error":{"type":"werbot_exception","reason":"werbot: connection to es-test failed"},"status":502}`, r.Body)
	assert.Equal(t, "1", r.Header.Get("X-Werbot-Response"))
	assert.Equal(t, "Elasticsearch", r.Header.Get("X-Elastic-Product"))
}
