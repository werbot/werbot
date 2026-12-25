package kubeproxy_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// forwardLine is a line of a port-forward.
type forwardLine struct {
	Kind, Decision, Command, Method, Path, Query, Error string
	Status                                              int
	ReqBytes                                            int64 `json:"req_bytes"`
	RespBytes                                           int64 `json:"resp_bytes"`
	DurationUS                                          int64 `json:"duration_us"`
	Impersonated                                        *struct{ User string }
}

func parseLine(t testing.TB, l string) (out forwardLine) {
	t.Helper()
	require.NoError(t, json.Unmarshal([]byte(l), &out))
	return out
}

// answerAll is a pod that reads a connection to its end and only then answers with
// the port and what it read.
func answerAll(port string, conn io.ReadWriteCloser) error {
	b, err := io.ReadAll(conn)
	if err != nil {
		return err
	}
	_, err = conn.Write(append([]byte(port+":"), b...))
	return err
}

// echoPort is a pod that gives back what it reads.
func echoPort(_ string, conn io.ReadWriteCloser) error {
	_, err := io.Copy(conn, conn)
	return err
}

// requirePass sends several connections at once to each port: the end of what one
// sends reaches the pod while its answer is still to come.
func requirePass(t *testing.T, addrs map[string]string) (sent int) {
	t.Helper()
	const letters, size = "abcd", 200 << 10
	var wg sync.WaitGroup
	for port, addr := range addrs {
		for i := range letters {
			wg.Go(func() {
				data := bytes.Repeat([]byte{letters[i]}, size)
				c, err := net.Dial("tcp", addr)
				if !assert.NoError(t, err) {
					return
				}
				defer c.Close() //nolint:errcheck // read to its end
				_ = c.SetDeadline(time.Now().Add(30 * time.Second))
				_, err = c.Write(data)
				assert.NoError(t, err)
				assert.NoError(t, c.(*net.TCPConn).CloseWrite())
				got, err := io.ReadAll(c)
				assert.NoError(t, err)
				assert.True(t, bytes.Equal(append([]byte(port+":"), data...), got), "port %s, connection %d: %d bytes", port, i, len(got))
			})
		}
	}
	wg.Wait()
	return len(addrs) * len(letters) * size
}

// kubectl port-forward works over both protocols and both ways to a session, with
// several ports and connections at once and bytes both ways; the API server sees the
// person's identity, and the journal has the start and the bytes.
func TestPortForward(t *testing.T) {
	eachForward(t, func(t *testing.T, front func(*forwardEnv, testing.TB) target, protocol string) {
		e := newForward(t, answerAll)
		addrs, stop := front(e, t).forward(t, protocol, "80", "9090")
		start := parseLine(t, e.waitLines(t, 1, 5*time.Second)[0])
		require.Equal(t, "stream_start", start.Kind)
		sent := requirePass(t, addrs)
		require.Positive(t, e.touches.Load())
		require.Len(t, e.sink.kept(), 1)
		stop()

		end := parseLine(t, e.waitLines(t, 2, 5*time.Second)[1])
		require.Equal(t, "request", end.Kind)
		require.Equal(t, http.StatusSwitchingProtocols, end.Status)
		require.Empty(t, end.Error)
		require.Positive(t, end.DurationUS)
		for _, n := range []int64{end.ReqBytes, end.RespBytes} { // with the frames around them
			require.Greater(t, n, int64(sent))
			require.Less(t, n, int64(sent)*11/10)
		}
		seen := e.only(t)
		for _, l := range []forwardLine{start, end} {
			require.Equal(t, "allow", l.Decision)
			require.Equal(t, seen.Method+" "+forwardPath, l.Command)
			require.Equal(t, forwardPath, l.Path)
			require.Equal(t, "werbot:alice", l.Impersonated.User)
		}
		requireAlice(t, seen)
		require.Equal(t, forwardPath, seen.Path)
		require.Equal(t, "HTTP/1.1", seen.Proto)
	})
}

// The ports of a client that names them in the request are in the journal, bounded,
// and nothing else of its query goes on.
func TestPortForwardPorts(t *testing.T) {
	e := newForward(t, echoPort)
	res := e.refused(t, http.MethodPost, forwardPath+"?ports=80&x=1&ports=9090", "", append(forwardSPDY[:2:2], "X-Stream-Protocol-Version: other")...)
	require.Equal(t, http.StatusForbidden, res.StatusCode)
	e.refused(t, http.MethodPost, forwardPath+"?ports="+strings.Repeat("8", 5000), "", forwardSPDY[:2]...)
	e.refused(t, http.MethodPost, forwardPath+"?x=1", "", forwardSPDY[:2]...)
	got := e.api.Requests()
	require.Equal(t, "ports=80&ports=9090", got[0].Query)
	require.Empty(t, got[2].Query)
	e.closeFn()
	lines := e.sink.kept()
	require.Len(t, lines, 6)
	for _, l := range lines[:2] {
		require.Equal(t, "ports=80&ports=9090", parseLine(t, l).Query)
	}
	for _, l := range lines[2:] {
		require.Less(t, len(parseLine(t, l).Query), 300)
	}
}

// A credential among the ports is masked before the cut, which could leave its head.
func TestPortForwardPortsMasked(t *testing.T) {
	e := newForward(t, echoPort)
	token := string(e.session.Secret.Values()[0])
	e.refused(t, http.MethodPost, forwardPath+"?ports="+strings.Repeat("8", 230)+"&ports="+token, "", forwardSPDY[:2]...)
	e.closeFn()
	require.Len(t, e.sink.kept(), 2)
	for _, l := range e.sink.kept() {
		require.Contains(t, l, "ports=888")
		requireNone(t, l, "the journal", token[:12])
	}
}

// Under a restriction of the session a port-forward is refused before anything
// leaves the gateway; the API stays open.
func TestPortForwardRestricted(t *testing.T) {
	for _, headers := range [][]string{forwardSPDY, wsForward} {
		e := newForward(t, echoPort)
		e.session.Restrictions = gateway.Restrictions{NoPortForward: true}
		e.serveFront(t)
		require.Equal(t, http.StatusOK, e.do(t, http.MethodGet, podsPath, "").StatusCode)
		conns := e.api.Conns()
		res := e.refused(t, http.MethodGet, forwardPath, "", headers...)
		requireStatus(t, res, http.StatusForbidden, "Forbidden", "werbot: port forwarding is restricted for this session")
		require.Len(t, e.api.Requests(), 1)
		require.Equal(t, conns, e.api.Conns())
		e.closeFn()
		got := parseLine(t, e.sink.kept()[1])
		require.Equal(t, "deny", got.Decision)
		require.Equal(t, http.StatusForbidden, got.Status)
	}
}

// A session without an identity at the cluster forwards nothing.
func TestPortForwardNeedsIdentity(t *testing.T) {
	e := newForward(t, echoPort)
	e.cfg.GroupMap[0].Groups = []string{"system:masters"}
	res := e.refused(t, http.MethodPost, forwardPath, "", forwardSPDY...)
	require.Equal(t, http.StatusForbidden, res.StatusCode)
	require.Zero(t, e.api.Conns())
}

// The place of a port-forward is one of those a session has for its streams, and it
// is free again after the end.
func TestPortForwardTakesPlace(t *testing.T) {
	e := newForward(t, echoPort)
	e.serveFront(t)
	addr := e.front.Listener.Addr().String()
	open := make([]*tunnel, 32)
	for i := range open {
		open[i] = openTunnel(t, addr, "SPDY", 0)
	}
	res := e.refused(t, http.MethodPost, forwardPath, "", forwardSPDY...)
	require.Equal(t, http.StatusTooManyRequests, res.StatusCode)
	require.Len(t, e.api.Requests(), len(open))
	require.NoError(t, open[0].conn.Close())
	e.waitLines(t, len(open)+2, 5*time.Second) // the starts, the refusal and the first end
	requireEcho(t, openTunnel(t, addr, "SPDY", 0).port(t, "80"))
	res = e.refused(t, http.MethodPost, forwardPath, "", forwardSPDY...)
	require.Equal(t, http.StatusTooManyRequests, res.StatusCode, "one end frees one place")
}

// wsForward are the headers of a WebSocket for a port-forward.
var wsForward = []string{"Connection: keep-alive, Upgrade", "Upgrade: websocket", "Sec-WebSocket-Version: 13",
	"Sec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==", "Sec-WebSocket-Protocol: " + tunnelProtocol}

// What is no upgrade of a port-forward is refused before a dial.
func TestPortForwardRefuses(t *testing.T) {
	const text = "werbot: a port-forward needs an upgrade to SPDY/3.1 or to a WebSocket"
	e := newForward(t, echoPort)
	e.serveFront(t)
	tn := openTunnel(t, e.front.Listener.Addr().String(), "WebSocket", 0)
	requireEcho(t, tn.port(t, "80"))
	conns := e.api.Conns()
	for name, tc := range map[string]struct {
		method, body string
		headers      []string
	}{
		"another protocol":  {http.MethodPost, "", []string{"Connection: Upgrade", "Upgrade: h2c"}},
		"two protocols":     {http.MethodPost, "", []string{"Connection: Upgrade", "Upgrade: SPDY/3.1", "Upgrade: h2c"}},
		"no Connection":     {http.MethodPost, "", forwardSPDY[1:]},
		"a body":            {http.MethodPost, "x", forwardSPDY},
		"WebSocket by POST": {http.MethodPost, "", wsForward},
		"another origin":    {http.MethodGet, "", append(wsForward[:5:5], "Origin: https://other.example.test")},
	} {
		requireStatus(t, e.refused(t, tc.method, forwardPath, tc.body, tc.headers...), http.StatusBadRequest, "BadRequest", text)
		require.Equal(t, conns, e.api.Conns(), name)
	}
	res := e.raw(t, "POST "+forwardPath, append(forwardSPDY[:3:3], "Transfer-Encoding: chunked", "\r\n0")...)
	requireStatus(t, res, http.StatusBadRequest, "BadRequest", text)
	require.Equal(t, conns, e.api.Conns())
}

// An upgrade to a proxy subresource is refused; the same path without one goes on.
func TestProxySubresourceUpgradeRejected(t *testing.T) {
	paths := []string{podsPath + "/web/proxy", podsPath + "/web/proxy/ws", "/api/v1/namespaces/default/services/web/proxy/ws", "/api/v1/nodes/n1/proxy/metrics"}
	e := newForward(t, echoPort)
	e.serveFront(t)
	for i, path := range paths {
		require.Equal(t, http.StatusOK, e.do(t, http.MethodGet, path, "").StatusCode, path)
		conns := e.api.Conns()
		for _, headers := range [][]string{forwardSPDY, wsForward} {
			requireStatus(t, e.refused(t, http.MethodGet, path, "", headers...), http.StatusBadRequest, "BadRequest", "werbot: upgrade is not supported for this path")
		}
		require.Len(t, e.api.Requests(), i+1)
		require.Equal(t, conns, e.api.Conns())
	}
	require.Len(t, e.journal(t), 3*len(paths))
}
