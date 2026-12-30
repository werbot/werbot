package kubeproxy_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

func TestProxyQuerylog(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	token := string(e.session.Secret.Values()[0])
	e.do(t, http.MethodGet, podsPath+"?labelSelector=app%3Dweb", "")
	e.do(t, http.MethodGet, podsPath+"/"+token, "")
	require.Len(t, e.journal(t), 2)
	got := e.lineOf(t, func(l line) bool { return l.Path == podsPath })
	require.Equal(t, "request", got.Kind)
	require.Equal(t, "allow", got.Decision)
	require.Equal(t, "GET "+podsPath, got.Command)
	require.Equal(t, []string{"GET", podsPath, "labelSelector=***"}, []string{got.Method, got.Path, got.Query})
	require.Equal(t, http.StatusOK, got.Status)
	require.Equal(t, "werbot:alice", got.Impersonated.User)
	require.Equal(t, aliceID.String(), got.Impersonated.UID)
	require.Equal(t, []string{"devs", "ops"}, got.Impersonated.Groups)
	for _, l := range e.sink.lines {
		requireNone(t, l, "the querylog", token, "Bearer")
		require.NotContains(t, l, `"classes"`)
		require.NotContains(t, l, `"approval"`)
	}
}

// A credential is hidden before a long path is cut, and what the session hides
// besides its credential is hidden too.
func TestQuerylogRedacted(t *testing.T) {
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{"/": func(http.ResponseWriter, *http.Request) {}}})
	token, prior := string(e.session.Secret.Values()[0]), newToken()
	e.hooks.Redact = func(s string) string { return strings.ReplaceAll(s, prior, "[redacted]") }
	for _, target := range []string{podsPath + "/" + prior + "/", "/api/v1/watch/pods/" + prior + "/"} {
		res := e.do(t, http.MethodGet, target+strings.Repeat("x", dbproxy.MaxLogText-len(target)-len(token)/2)+token, "")
		require.Equal(t, http.StatusOK, res.StatusCode)
	}
	require.Len(t, e.journal(t), 3)
	for _, l := range e.sink.lines {
		requireNone(t, l, "the querylog", token, token[:len(token)/2-1], prior)
	}
}

func TestCloseEndsConnections(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	e.do(t, http.MethodGet, podsPath, "")
	require.Equal(t, 1, e.api.Open())
	e.journal(t)
	require.Eventually(t, func() bool { return e.api.Open() == 0 }, 5*time.Second, time.Millisecond)
}

// raw sends the request line as it is and returns the answer.
func (e *env) raw(t *testing.T, line string, headers ...string) answer {
	t.Helper()
	return e.kept(t)(line, headers...)
}

// kept is raw over one connection.
func (e *env) kept(t *testing.T) func(line string, headers ...string) answer {
	t.Helper()
	if e.front == nil {
		e.start(t, nil)
	}
	c, err := net.Dial("tcp", e.front.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	br := bufio.NewReader(c)
	return func(line string, headers ...string) answer {
		t.Helper()
		_, err := io.WriteString(c, line+" HTTP/1.1\r\nHost: cluster.apps.test\r\n"+strings.Join(append(headers, "\r\n"), "\r\n"))
		require.NoError(t, err)
		method, _, _ := strings.Cut(line, " ")
		res, err := http.ReadResponse(br, &http.Request{Method: method})
		require.NoError(t, err)
		return read(t, res)
	}
}

func TestAmbiguousPathRejected(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	e.raw(t, "GET //api/v1/./namespaces/x/../default/%70ods", "Connection: close")
	require.Equal(t, podsPath, e.only(t).Path)

	paths := []string{"/api/v1/namespaces/default%2Fpods", "/api/v1/%252e", "/../api", `/api\v1`, "/api/v1/%00"}
	for _, p := range paths {
		res := e.raw(t, "GET "+p, "Connection: close")
		requireStatus(t, res, 400, "BadRequest", "werbot: ambiguous request path")
	}
	require.Len(t, e.api.Requests(), 1)
	got := e.refusals(t, 1)
	require.Len(t, got, len(paths))
	for i, l := range got {
		require.Equal(t, []any{"request", "deny", 400, "werbot: ambiguous request path"}, []any{l.Kind, l.Decision, l.Status, l.Error}, paths[i])
	}
}

func TestTargetIsNoPath(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	res := e.raw(t, "GET "+podsPath, "Connection: close")
	require.Equal(t, http.StatusOK, res.StatusCode)
	for _, line := range []string{
		"CONNECT 127.0.0.1:443", "CONNECT " + podsPath, "PROPFIND *", "GET http://cluster.apps.test" + podsPath, "GET http://cluster.apps.test", "GET mailto:a",
	} {
		res := e.raw(t, line, "Connection: close")
		requireStatus(t, res, 400, "BadRequest", "werbot: ambiguous request path")
	}
	require.Len(t, e.api.Requests(), 1)
}

// Nothing is upgraded, wherever the request points.
func TestUpgradeRefused(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	res := e.raw(t, "GET "+podsPath+"/web/exec?command=id", "Connection: close")
	require.Equal(t, http.StatusOK, res.StatusCode) // it carries no upgrade: the API server refuses it itself

	const ws, spdy = "Upgrade: websocket", "Upgrade: SPDY/3.1"
	targets := []string{
		"GET " + podsPath + "/web/exec/x?command=id", "POST " + podsPath + "/web/exec/x?command=id", "GET " + podsPath + "/web/proxy/ws",
		"GET /api/v1/namespaces/default/services/web/proxy/ws", "GET /api/v1/nodes/n1/proxy/exec/default/web/c", "GET " + podsPath, "GET /",
	}
	n, ask := 0, e.kept(t)
	for _, target := range targets {
		for _, headers := range [][]string{
			{"Connection: Upgrade", ws}, {"Connection: Upgrade", spdy}, {"Connection: keep-alive, upgrade", "Upgrade: other"},
			{"Connection: Upgrade"}, {ws},
		} {
			res := ask(target, append(headers, "Content-Length: 0", "Sec-WebSocket-Version: 13", "Sec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==")...)
			requireStatus(t, res, 400, "BadRequest", "werbot: upgrade is not supported for this path")
			n++
		}
	}
	require.Len(t, e.api.Requests(), 1)
	got := e.refusals(t, 1)
	require.Len(t, got, n)
	for _, l := range got {
		require.Equal(t, "deny", l.Decision)
	}
}

// The kubelet runs a command in a container for a plain request, which its node's
// proxy subresource passes on: that would be an exec without a recording.
func TestNodeProxyCommandRefused(t *testing.T) {
	const node = "/api/v1/nodes/"
	passes := []string{
		"GET " + node + "n1/proxy/metrics/cadvisor", "HEAD " + node + "n1/proxy/healthz", "GET " + node + "n1:10250/proxy/stats/summary",
		"GET " + node + "https:n1:10250/proxy/configz", "GET " + node + "n1/proxy/logs/", "GET " + node + "n1/proxy/pods", "GET " + node + "n1/proxy/runningpods/",
		"GET " + node + "n1/proxy/containerLogs/default/web/c", "POST /api/v1/namespaces/default/pods/web/proxy/run/x",
		"POST /api/v1/namespaces/default/services/web/proxy/run/x", "GET " + node + "n1", "PATCH " + node + "n1/status", "GET " + node + "proxy",
	}
	refused := []string{
		"POST " + node + "n1/proxy/run/default/web/c", "GET " + node + "n1/proxy/run/default/web/c", "PUT " + node + "n1:10250/proxy/run/default/web/c",
		"POST " + node + "https:n1:10250/proxy/run/default/web/c", "POST " + node + "n1/%70roxy/%72un/default/web/c", "POST " + node + "n1/proxy/metrics/../run/x",
		"POST " + node + "n1/proxy/exec/default/web/c", "GET " + node + "n1/proxy/attach/default/web/c", "GET " + node + "n1/proxy/portForward/default/web",
		"GET " + node + "n1/proxy", "GET " + node + "n1/proxy/", "GET " + node + "n1/proxy/Metrics", "GET " + node + "n1/proxy/metricsx", "GET " + node + "n1/proxy/debug/pprof/",
		"POST " + node + "n1/proxy/metrics", "DELETE " + node + "n1/proxy/pods", "POST /api/v1/namespaces/x/nodes/n1/proxy/run/x", "POST /api/v1/watch/nodes/n1/proxy/run/x",
	}
	e := newEnv(t, kubetest.Options{})
	e.start(t, nil)
	for _, line := range passes {
		require.Equal(t, http.StatusOK, e.raw(t, line, "Connection: close").StatusCode, line)
	}
	require.Len(t, e.api.Requests(), len(passes))
	ask := e.kept(t)
	for _, line := range refused {
		requireStatus(t, ask(line, "Content-Length: 0"), 400, "BadRequest", "werbot: this path of a node is not supported")
	}
	require.Len(t, e.api.Requests(), len(passes))
	got := e.refusals(t, len(passes))
	require.Len(t, got, len(refused))
	for i, l := range got {
		require.Equal(t, []any{"request", "deny", 400, "werbot: this path of a node is not supported"}, []any{l.Kind, l.Decision, l.Status, l.Error}, refused[i])
	}
}

// A request the proxy core refuses acts as nobody.
func TestForeignOriginRefused(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	require.Equal(t, http.StatusOK, e.do(t, http.MethodPost, podsPath, "{}").StatusCode)
	require.Equal(t, http.StatusForbidden, e.do(t, http.MethodPost, podsPath, "{}", "Origin: https://other.example.test").StatusCode)
	require.Len(t, e.journal(t), 2)
	require.NotNil(t, e.lineOf(t, func(l line) bool { return l.Decision == "allow" }).Impersonated)
	require.Nil(t, e.lineOf(t, func(l line) bool { return l.Decision == "deny" }).Impersonated)
	require.Len(t, e.api.Requests(), 1)
}

func TestUpstreamRedirectNotFollowed(t *testing.T) {
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{
		"/moved": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/version", http.StatusTemporaryRedirect)
		},
	}})
	res := e.do(t, http.MethodGet, "/moved", "")
	require.Equal(t, http.StatusTemporaryRedirect, res.StatusCode)
	require.Equal(t, "/moved", e.only(t).Path)
}

// The marks of the gateway are on its own answers only.
func TestAnswerMarks(t *testing.T) {
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{
		"/marked": func(w http.ResponseWriter, _ *http.Request) {
			for _, k := range []string{gateway.AnswerMark, gateway.ApprovalMark} {
				w.Header().Set(k, gateway.GatewayMark)
				w.Header().Add("Trailer", k)
			}
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{}")
		},
	}})
	hints := e.raw(t, "GET /marked", "Connection: close")
	require.Equal(t, http.StatusEarlyHints, hints.StatusCode)
	res := e.do(t, http.MethodGet, "/marked", "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	for _, k := range []string{gateway.AnswerMark, gateway.ApprovalMark} {
		require.Empty(t, hints.Header.Values(k))
		require.Empty(t, res.Header.Values(k))
		require.Empty(t, res.Trailer.Values(k))
	}
	res = e.do(t, http.MethodGet, "/api/%2f", "")
	requireStatus(t, res, 400, "BadRequest", "werbot: ambiguous request path")
}

func TestAPIServerUnavailable(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	token := string(e.session.Secret.Values()[0])
	res := e.do(t, http.MethodGet, podsPath, "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	e.api.Close()
	res = e.do(t, http.MethodGet, podsPath, "")
	requireStatus(t, res, 503, "ServiceUnavailable", unavailable)
	requireNone(t, res.Body, "the answer", token, "127.0.0.1", e.api.URL.Port())
	require.Len(t, e.journal(t), 2)
	require.NotEmpty(t, e.lineOf(t, func(l line) bool { return l.Status == 503 }).Error)
	requireNone(t, strings.Join(e.sink.lines, "\n"), "the querylog", token, e.api.URL.Port())

	for text, failure := range map[string]error{unavailable: errors.New("10.0.0.1: refused"), unavailable + ": no answer in time": os.ErrDeadlineExceeded} {
		e := newEnv(t, kubetest.Options{})
		e.session.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, failure }
		res := e.do(t, http.MethodPost, podsPath, "{}")
		requireStatus(t, res, 503, "ServiceUnavailable", text)
	}
}
