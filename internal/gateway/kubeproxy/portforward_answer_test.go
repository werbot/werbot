package kubeproxy_test

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// Of the client's headers the API server gets those of the protocol only, without
// the token a browser puts there; a trailer never comes.
func TestPortForwardClientCredentialsStripped(t *testing.T) {
	theirs := newToken()
	more := []string{
		"Authorization: Bearer " + theirs, "Cookie: a=" + theirs, "Proxy-Authorization: " + theirs,
		"Impersonate-User: " + theirs, "impersonate_group: " + theirs, "Impersonate-Extra-Scopes: " + theirs,
		"X-Remote-User: " + theirs, "X-Forwarded-For: " + theirs, "Forwarded: for=" + theirs, "X-Forwarded-Proto: " + theirs, "X-Real-Ip: " + theirs,
		"Audit-ID: " + theirs, "X-Original-Url: " + theirs, "Trailer: Impersonate-User",
		"Sec-WebSocket-Protocol: base64url.bearer.authorization.k8s.io." + theirs + ", v4.channel.k8s.io,BASE64URL.bearer.authorization.k8s.io." + theirs,
		"Connection: Impersonate-User, Impersonate-Uid, Authorization, Sec-WebSocket-Protocol", "User-Agent: kubectl/v1.37",
	}
	for name, headers := range map[string][]string{"WebSocket": wsForward, "SPDY": forwardSPDY} {
		t.Run(name, func(t *testing.T) {
			e := newForward(t, echoPort)
			ws := name == "WebSocket"
			res := e.open(t, map[bool]string{true: http.MethodGet, false: http.MethodPost}[ws], forwardPath, "", append(headers[:len(headers):len(headers)], more...)...)
			defer res.Body.Close() //nolint:errcheck // an upgraded connection
			require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
			seen := e.only(t)
			requireAlice(t, seen)
			require.Equal(t, "kubectl/v1.37", seen.Header.Get("User-Agent"))
			require.Empty(t, seen.Trailer)
			require.Len(t, seen.Header["Authorization"], 1)
			for name, vs := range seen.Header {
				requireNone(t, strings.Join(vs, " "), name, theirs)
				require.NotContains(t, strings.ToLower(name), "forwarded")
			}
			if ws {
				require.Equal(t, []string{tunnelProtocol + ", v4.channel.k8s.io"}, seen.Header["Sec-Websocket-Protocol"])
			}
		})
	}
	t.Run("a certificate as the credential", func(t *testing.T) {
		e := newForward(t, echoPort)
		e.session.Secret = certConfig(e.api.CA.Issue(t, "gateway"))
		res := e.open(t, http.MethodGet, forwardPath, "", append(wsForward[:5:5], more...)...)
		defer res.Body.Close() //nolint:errcheck // an upgraded connection
		require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
		require.Equal(t, "gateway", e.only(t).Client)
		require.Empty(t, e.only(t).Header["Authorization"])
	})
}

// rawAnswer is a cluster that answers a port-forward with the bytes of text and
// keeps the connection until the gateway closes it.
func rawAnswer(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close() //nolint:errcheck // the gateway closed it
		_, _ = io.WriteString(c, text)
		_, _ = io.Copy(io.Discard, rw)
	}
}

const (
	switching = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "
	marks     = "Werbot-Answer: gateway\r\nwerbot_answer: gateway\r\nWerbot-Approval-Id: x\r\n"
)

// newRawForward is a session whose cluster answers a port-forward with text; out has
// the connections to it.
func newRawForward(t *testing.T, text string) (e *env, out *outbound) {
	t.Helper()
	noNewGoroutines(t)
	e, out = newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ForwardPath: rawAnswer(text)}}), &outbound{}
	e.session.Dial = out.through(e.dials.dial)
	return e, out
}

// No answer of the cluster has a mark of the gateway: not in its headers, not in
// one before the answer and not in a trailer. The switch is in words of the gateway.
func TestPortForwardAnswerMarks(t *testing.T) {
	const early = "HTTP/1.1 103 Early Hints\r\n" + marks + "\r\n"
	for name, tc := range map[string]struct {
		answer string
		code   int
	}{
		"switch":  {early + "HTTP/1.1 101 10.1.2.3\r\nConnection: Upgrade, x-a\r\nUpgrade: SPDY/3.1\r\nUpgrade: h2c\r\nX-Stream-Protocol-Version: portforward.k8s.io\r\nSet-Cookie: a=b\r\n" + marks + "\r\n", 101},
		"refusal": {early + "HTTP/1.1 403 Forbidden\r\nTransfer-Encoding: chunked\r\nTrailer: Werbot-Answer\r\n" + marks + "\r\n2\r\nno\r\n0\r\n" + marks + "\r\n", 403},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := newRawForward(t, tc.answer)
			e.start(t, nil)
			g := (&half{addr: e.front.Listener.Addr().String()}).dial(t)
			_, err := io.WriteString(g, "POST "+forwardPath+" HTTP/1.1\r\nHost: prod\r\nContent-Length: 0\r\n"+strings.Join(forwardSPDY, "\r\n")+"\r\n\r\n")
			require.NoError(t, err)
			res, err := http.ReadResponse(bufio.NewReader(g), nil)
			require.NoError(t, err)
			require.Equal(t, tc.code, res.StatusCode, "the first answer")
			if tc.code != 101 {
				_, err = io.ReadAll(res.Body)
				require.NoError(t, err)
			} else {
				require.Equal(t, "101 Switching Protocols", res.Status)
				require.Equal(t, []string{"Upgrade"}, res.Header["Connection"])
				require.Equal(t, []string{"SPDY/3.1"}, res.Header["Upgrade"])
			}
			require.NoError(t, res.Body.Close())
			require.Empty(t, res.Trailer)
			for name := range res.Header {
				require.NotContains(t, strings.ToLower(name), "werbot")
				require.NotEqual(t, "Set-Cookie", name)
			}
		})
	}
}

// An answer that switches to what the client did not ask for, or does not switch, is
// no answer for the client; the connection to the cluster is closed.
func TestPortForwardSwitchChecked(t *testing.T) {
	const wsAnswer = switching + "websocket\r\nSec-WebSocket-Accept: x\r\n"
	for name, tc := range map[string]struct {
		answer  string
		headers []string
		code    int
	}{
		"as offered":                   {switching + "SPDY/3.1\r\nX-Stream-Protocol-Version: portforward.k8s.io\r\n\r\n", forwardSPDY, 101},
		"another protocol":             {switching + "h2c\r\n\r\n", forwardSPDY, 503},
		"no Connection":                {"HTTP/1.1 101 Switching Protocols\r\nUpgrade: SPDY/3.1\r\n\r\n", forwardSPDY, 503},
		"another version":              {switching + "SPDY/3.1\r\nX-Stream-Protocol-Version: v4.channel.k8s.io\r\n\r\n", forwardSPDY, 503},
		"offered over a WebSocket":     {wsAnswer + "Sec-WebSocket-Protocol: " + tunnelProtocol + "\r\n\r\n", wsForward, 101},
		"not offered over a WebSocket": {wsAnswer + "Sec-WebSocket-Protocol: v4.channel.k8s.io\r\n\r\n", wsForward, 503},
		"two over a WebSocket":         {wsAnswer + "Sec-WebSocket-Protocol: " + tunnelProtocol + "\r\nSec-WebSocket-Protocol: x\r\n\r\n", wsForward, 503},
		"an answer that is no refusal": {"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok", forwardSPDY, 503},
		"a redirect":                   {"HTTP/1.1 302 Found\r\nLocation: https://10.1.2.3/\r\nContent-Length: 0\r\n\r\n", forwardSPDY, 503},
		"headers without a bound":      {switching + "SPDY/3.1\r\nX: " + strings.Repeat("x", 80<<10) + "\r\n\r\n", forwardSPDY, 503},
	} {
		t.Run(name, func(t *testing.T) {
			e, out := newRawForward(t, tc.answer)
			res := e.open(t, http.MethodGet, forwardPath, "", tc.headers...)
			require.Equal(t, tc.code, res.StatusCode)
			if tc.code == 101 {
				require.NoError(t, res.Body.Close())
			} else {
				requireStatus(t, read(t, res), 503, "ServiceUnavailable", "werbot: kubernetes API unavailable")
			}
			require.Len(t, out.conns, 1)
			require.Eventually(t, func() bool { return out.open.Load() == 0 }, 5*time.Second, time.Millisecond, "the connection to the cluster stays")
		})
	}
}

// A refusal of the cluster reaches the client with its status and words; a page of
// something between them does not, nor a 401, which is about the gateway.
func TestPortForwardRefusedByCluster(t *testing.T) {
	const forbidden = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"pods \"web\" is forbidden","reason":"Forbidden","code":403}`
	answer := func(code int, contentType, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("X-Upstream", "10.1.2.3")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		code   int
		text   string
	}{
		"status": {answer(403, "application/json", forbidden), 403, `pods \"web\" is forbidden`},
		"page":   {answer(502, "text/html", "<b>proxy 10.1.2.3</b>"), 502, "Bad Gateway"},
		"401":    {answer(401, "application/json", "{}"), 503, "the cluster refused the gateway's credential"},
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ForwardPath: tc.answer}})
			res := e.do(t, http.MethodPost, forwardPath, "", forwardSPDY...)
			require.Equal(t, tc.code, res.StatusCode)
			require.Equal(t, "application/json", res.Header.Get("Content-Type"))
			require.Contains(t, res.Body, tc.text)
			requireNone(t, res.Body+strings.Join(res.Header["X-Upstream"], ""), "the answer", "10.1.2.3")
			e.closeFn()
			lines := e.sink.kept()
			require.Len(t, lines, 2)
			got := parseLine(t, lines[1])
			require.Equal(t, tc.code, got.Status)
			require.Zero(t, got.ReqBytes+got.RespBytes)
		})
	}
}

// Every connection goes through the dialer of the session, to a server with a
// certificate the config names; an error names no address.
func TestPortForwardWayOut(t *testing.T) {
	refused := func(t *testing.T, e *forwardEnv, text string) {
		t.Helper()
		requireStatus(t, e.refused(t, http.MethodPost, forwardPath, "", forwardSPDY...), 503, "ServiceUnavailable", "werbot: kubernetes API unavailable"+text)
		require.Empty(t, e.api.Requests())
		e.closeFn()
		got := parseLine(t, e.sink.kept()[1])
		require.Equal(t, 503, got.Status)
		require.Equal(t, "werbot: kubernetes API unavailable"+text, got.Error)
	}
	t.Run("dialer", func(t *testing.T) {
		e := newForward(t, echoPort)
		e.dials.to = e.api.URL.Host
		e.cfg.Server = "https://127.0.0.1:1"
		e.serveFront(t)
		requireEcho(t, openTunnel(t, e.front.Listener.Addr().String(), "SPDY", 0).port(t, "80"))
		require.Equal(t, []string{"127.0.0.1:1"}, e.dials.addrs)
	})
	t.Run("certificate", func(t *testing.T) {
		e := newForward(t, echoPort)
		e.cfg.CaPem = kubetest.NewCA(t).PEM
		refused(t, e, ": its certificate is not trusted")
	})
	t.Run("no server", func(t *testing.T) {
		e := newForward(t, echoPort)
		e.dials.to = "127.0.0.1:1"
		refused(t, e, "")
	})
	t.Run("no answer", func(t *testing.T) {
		kubeproxy.SetStreamTimes(t, 0, 0, 200*time.Millisecond)
		noNewGoroutines(t)
		e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ForwardPath: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }}})
		res := e.do(t, http.MethodPost, forwardPath, "", forwardSPDY...)
		requireStatus(t, res, 503, "ServiceUnavailable", "werbot: kubernetes API unavailable: no answer in time")
	})
}
