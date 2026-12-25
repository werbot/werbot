package kubeproxy_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// call is the exec of args as alice, with stdout and what more asks for.
func (e *env) call(t testing.TB, args []string, more ...string) kubeproxy.ExecCall {
	t.Helper()
	id, err := kubeproxy.NewIdentity(e.session, e.cfg)
	require.NoError(t, err)
	q := url.Values{"command": args, "stdout": {"true"}}
	for _, name := range more {
		q.Set(name, "true")
	}
	return kubeproxy.ExecCall{Path: execPath, Query: q, As: id}
}

// run runs args and returns their output.
func (e *env) run(t testing.TB, c *kubeproxy.Cluster, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := c.Exec(t.Context(), e.call(t, args), kubeproxy.Streams{Stdout: &out})
	return out.String(), err
}

// The exec goes to the API server by HTTP/1.1, which it may otherwise not use, as
// the user of the session, with the credential of the gateway and nothing else.
func TestExecRequest(t *testing.T) {
	e := newShell(t)
	c := e.cluster(t)
	e.cfg.Server += "/k8s/clusters/c1"
	behind := e.cluster(t)
	out, err := e.run(t, c, "echo", "a b", "&c=d")
	require.NoError(t, err)
	require.Equal(t, "a b &c=d\n", out)
	seen := e.only(t)
	require.Equal(t, []string{http.MethodPost, execPath, "command=echo&command=a+b&command=%26c%3Dd&stdout=true", "HTTP/1.1"},
		[]string{seen.Method, seen.Path, seen.Query, seen.Proto})
	require.Equal(t, []string{"werbot:alice", aliceID.String()}, []string{seen.User, seen.UID})
	require.Equal(t, []string{"devs", "ops"}, seen.Groups)
	require.Equal(t, map[string][]string{"werbot.io/session": {sessionID.String()}}, seen.Extra)
	var names []string
	for name := range seen.Header {
		if !strings.HasPrefix(name, "Impersonate-") {
			names = append(names, name)
		}
	}
	require.ElementsMatch(t, []string{"Authorization", "Connection", "Upgrade", "X-Stream-Protocol-Version", "User-Agent", "Content-Length"}, names)

	_, err = e.run(t, behind, "echo")
	require.Error(t, err, "the fake has no such path")
	require.Equal(t, "/k8s/clusters/c1"+execPath, e.api.Requests()[1].Path)
}

// What a client sends as an identity or a credential does not reach the API server
// through an exec.
func TestExecClientCredentialsStripped(t *testing.T) {
	e := newShell(t)
	g, token := e.relay(t), newToken()
	r := asExec(http.MethodGet, append(wsHeaders, "Authorization: Bearer "+token, "Impersonate-User: root", "Impersonate-Group: system:masters",
		"impersonate_user: root", "Impersonate-Extra-Scopes: all", "X-Remote-User: root", "Cookie: a="+token)...)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(g.cfg.CAData))
	r.URL.Scheme, r.RequestURI, r.URL.Host, r.URL.RawQuery = "https", "", strings.TrimPrefix(g.url, "https://"), "stdout=1&command=echo"
	res, err := (&http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, DisableKeepAlives: true}).RoundTrip(r)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
	out := make([]byte, 0, 1024)
	for !bytes.Contains(out, []byte(`"Success"`)) { // positive control: the exec ran to its end
		n, err := res.Body.Read(out[len(out):cap(out)])
		require.NoError(t, err)
		out = out[:len(out)+n]
	}
	require.NoError(t, res.Body.Close())
	seen := e.only(t)
	require.Equal(t, "werbot:alice", seen.User)
	require.Equal(t, []string{"devs", "ops"}, seen.Groups)
	require.Len(t, seen.Extra, 1)
	require.Len(t, seen.Header.Values("Authorization"), 1)
	for name, vs := range seen.Header {
		require.NotContains(t, []string{"Cookie", "X-Remote-User", "Impersonate_user"}, name)
		requireNone(t, strings.Join(vs, " "), name, token)
	}
}

// Without a user the exec would run with the rights of the gateway.
func TestExecNeedsIdentity(t *testing.T) {
	e := newShell(t)
	c := e.cluster(t)
	_, err := e.run(t, c, "echo")
	require.NoError(t, err)
	call := e.call(t, []string{"echo"})
	call.As.User = ""
	require.Error(t, c.Exec(t.Context(), call, kubeproxy.Streams{Stdout: io.Discard}))
	require.Equal(t, 1, e.api.Conns())
}

// Every connection of an exec is made by the dialer of the session, to the address
// of the resource; the proxy variables, which TestMain sets, lead nowhere.
func TestExecDialsThroughSession(t *testing.T) {
	e := newShell(t)
	e.dials.to = e.api.URL.Host
	e.cfg.Server = "https://" + kubetest.Host
	c := e.cluster(t)
	for range 2 {
		_, err := e.run(t, c, "echo")
		require.NoError(t, err)
	}
	require.Equal(t, []string{kubetest.Host + ":443", kubetest.Host + ":443"}, e.dials.addrs)
	require.Equal(t, 2, e.api.Conns())

	refused := errors.New("not allowed")
	e.session.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, refused }
	_, err := e.run(t, e.cluster(t), "echo")
	require.ErrorIs(t, err, refused)
	require.Equal(t, 2, e.api.Conns())
}

func TestExecCertificateChecked(t *testing.T) {
	e := newShell(t)
	_, err := e.run(t, e.cluster(t), "echo")
	require.NoError(t, err)
	for name, change := range map[string]func(){
		"another CA": func() { e.cfg.CaPem = kubetest.NewCA(t).PEM },
		"no CA":      func() { e.cfg.CaPem = "" },
		"another name": func() {
			e.cfg.CaPem, e.cfg.Server, e.dials.to = e.api.CA.PEM, "https://other.example.test", e.api.URL.Host
		},
	} {
		change()
		_, err := e.run(t, e.cluster(t), "echo")
		require.ErrorContains(t, err, "certificate", name)
		require.Len(t, e.api.Requests(), 1, name)
		requireSays(t, err, "werbot: kubernetes API unavailable: its certificate is not trusted")
	}
}

// requireSays checks what the client of a command that ended with err is told.
func requireSays(t testing.TB, err error, message string) {
	t.Helper()
	require.Contains(t, string(kubeproxy.StatusOf(err)), `"message":"`+message+`"`)
}

// The words of the cluster about a refused exec reach the client, those of
// something between do not; no redirect is followed.
func TestExecRefusedByCluster(t *testing.T) {
	answer := func(code int, contentType, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Location", "https://other.example.test/")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		want   kubeproxy.StatusError
	}{
		"API server": {answer(403, "application/json", `{"kind":"Status","message":"pods \"web\" is forbidden","reason":"Forbidden","code":403}`),
			kubeproxy.StatusError{Code: 403, Reason: "Forbidden", Message: `pods "web" is forbidden`}},
		"kubelet":  {answer(400, "text/plain; charset=utf-8", "container not found (\"app\")\n"), kubeproxy.StatusError{Code: 400, Message: `container not found ("app")`}},
		"page":     {answer(502, "text/html", "<b>proxy 10.1.2.3</b>"), kubeproxy.StatusError{Code: 502, Message: "werbot: the cluster refused the upgrade: Bad Gateway"}},
		"redirect": {answer(302, "text/html", ""), kubeproxy.StatusError{Code: 302, Message: "werbot: the cluster refused the upgrade: Found"}},
		"OK":       {answer(200, "application/json", "{"), kubeproxy.StatusError{Code: 200, Message: "werbot: the cluster refused the upgrade: OK"}},
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: c.answer}})
			_, err := e.run(t, e.cluster(t), "echo")
			require.Equal(t, &c.want, err)
			require.Len(t, e.api.Requests(), 1)
			require.Eventually(t, func() bool { return e.api.Open() == 0 }, 5*time.Second, time.Millisecond, "the connection is closed")
		})
	}
	t.Run("credential", func(t *testing.T) {
		e := newShell(t)
		c := e.cluster(t)
		e.api.SetToken(newToken())
		_, err := e.run(t, c, "echo")
		requireSays(t, err, "werbot: kubernetes API unavailable: the cluster refused the gateway's credential")
	})
	for name, c := range map[string]struct{ from, to, err string }{
		"version":       {"v4.channel", "v3.channel", "another stream protocol"}, // refused by its answer, not by a timeout
		"protocol":      {"SPDY/3.1", "websocket", "another stream protocol"},
		"longer header": {"Connection", "X: " + strings.Repeat("x", 65<<10) + "\r\nConnection", "headers exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: rawCluster(strings.Replace(switched, c.from, c.to, 1), func(_ *http.Request, c net.Conn) { drain(c) })}})
			closed := e.countCloses()
			_, err := e.run(t, e.cluster(t), "echo")
			require.ErrorContains(t, err, c.err)
			require.EqualValues(t, 1, closed.Load())
			requireSays(t, err, "werbot: kubernetes API unavailable")
		})
	}
}

// What an error says about the network stays in the gateway.
func TestStatusHidesNetwork(t *testing.T) {
	err := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: 10.1.2.3:6443 refused")}
	require.NotContains(t, string(kubeproxy.StatusOf(err)), "10.1.2.3")
	requireSays(t, err, "werbot: kubernetes API unavailable")
	require.Contains(t, string(kubeproxy.StatusOf(nil)), `"status":"Success"`)
}
