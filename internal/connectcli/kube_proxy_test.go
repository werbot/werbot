package connectcli

import (
	"bufio"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/sshdgram"
)

// upgrade answers 101, sends back what it reads and says "bye" after the end.
func upgrade(w http.ResponseWriter, r *http.Request) {
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close() //nolint:errcheck // test server
	_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+r.Header.Get("Upgrade")+"\r\n\r\n")
	_, _ = io.Copy(conn, brw)
	_, _ = io.WriteString(conn, "bye")
}

// dialUpgrade opens an upgraded connection through the local port.
func dialUpgrade(t *testing.T, c *cluster, protocol string) (*tls.Conn, *bufio.Reader) {
	t.Helper()
	conf, err := tlsOf(c)
	require.NoError(t, err)
	conn, err := tls.Dial("tcp", c.addr, conf) //nolint:noctx // loopback
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = io.WriteString(conn, "POST /api/v1/namespaces/a/pods/b/exec HTTP/1.1\r\nHost: "+c.addr+"\r\nAuthorization: Bearer "+c.rest.BearerToken+
		"\r\nConnection: Upgrade\r\nUpgrade: "+protocol+"\r\n\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil) //nolint:bodyclose // a 101 has none
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
	return conn, br
}

// The local port carries an upgrade both ways, with the half-close of each side.
func TestConnectKubernetesUpgrade(t *testing.T) {
	for _, protocol := range []string{"SPDY/3.1", "websocket"} {
		g, cfg := startCluster(t, clusterInfo, upgrade)
		c := startConnected(t, cfg)
		conn, br := dialUpgrade(t, c, protocol)
		_, err := io.WriteString(conn, "ping")
		require.NoError(t, err)
		got := make([]byte, 4)
		_, err = io.ReadFull(br, got)
		require.NoError(t, err)
		assert.Equal(t, "ping", string(got), protocol)
		require.NoError(t, conn.CloseWrite())
		rest, err := io.ReadAll(br)
		require.NoError(t, err)
		assert.Equal(t, "bye", string(rest), "what the server says after our end still arrives")
		assert.Empty(t, g.requests()[0].Header.Values("Authorization"))
		require.NoError(t, c.stop(t))
	}
}

// An open upgraded connection does not hold the end of werbot connect.
func TestConnectKubernetesStopWithOpenUpgrade(t *testing.T) {
	_, cfg := startCluster(t, clusterInfo, upgrade)
	c := startConnected(t, cfg)
	_, br := dialUpgrade(t, c, "SPDY/3.1")
	require.NoError(t, c.stop(t), "Run returns within 1s of the cancel")
	_, err := br.ReadByte()
	assert.Error(t, err, "the connection is closed")
	noKubeconfigLeft(t)
}

// A watch arrives as it is written, not when it ends.
func TestConnectKubernetesWatch(t *testing.T) {
	end := make(chan struct{})
	_, cfg := startCluster(t, clusterInfo, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ADDED\n")
		_ = http.NewResponseController(w).Flush()
		<-end
	})
	c := startConnected(t, cfg)
	defer close(end)
	conf, err := tlsOf(c)
	require.NoError(t, err)
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: conf}, Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, c.rest.Host+"/api/v1/pods?watch=true", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+c.rest.BearerToken)
	res, err := hc.Do(req)
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test client
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "ADDED\n", line)
}

// --once: the first connection that shows the token is the only one.
func TestConnectKubernetesOnce(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	cfg.Once = true
	c := startConnected(t, cfg)
	conf, err := tlsOf(c)
	require.NoError(t, err)
	tr := &http.Transport{TLSClientConfig: conf}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	for i := range 3 {
		req, err := http.NewRequest(http.MethodGet, c.rest.Host+"/api", nil)
		require.NoError(t, err)
		if i > 0 { // a request without the token does not use up the port
			req.Header.Set("Authorization", "Bearer "+c.rest.BearerToken)
		}
		res, err := hc.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		assert.Equal(t, []int{403, 200, 200}[i], res.StatusCode)
		if i == 0 {
			tr.CloseIdleConnections()
		}
	}
	assert.Equal(t, int64(1), g.streams.Load())
	dialRefused(t, c.addr, "--once: no second connection")
}

// A refusal of the gateway reaches kubectl and the terminal in its words.
func TestConnectKubernetesRefusedByGateway(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	g.refuse = "Access denied"
	c := startConnected(t, cfg)
	code, body := get(t, c.rest, "/api")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	st := decodeStatus(t, strings.NewReader(body))
	assert.Equal(t, "Access denied", st.Message)
	assert.Equal(t, "Status", st.Kind)
	require.Eventually(t, func() bool { return strings.Contains(c.stderr.String(), "Access denied\n") }, 5*time.Second, 5*time.Millisecond)
}

// The gateway keeps the word about the token for one resource on one SSH
// connection, and the name of a connection may come to mean another resource:
// the port says it before every channel.
func TestConnectKubernetesSignsBeforeEveryChannel(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	c := startConnected(t, cfg)
	once := func() {
		hc, tr := newClient(t, c)
		defer tr.CloseIdleConnections()
		code, _ := send(t, hc, c, c.rest.BearerToken)
		assert.Equal(t, http.StatusOK, code)
	}
	once()
	once()
	g.drop()
	require.Eventually(t, func() bool { return strings.Contains(c.stderr.String(), "prod: reconnected\n") }, 5*time.Second, 5*time.Millisecond)
	once()
	sign := "resource " + sshdgram.LocalTokenSign
	assert.Equal(t, []string{"resource", sign, "open", sign, "open", sign, "open"}, g.told())
}

// newClient trusts the port's certificate and keeps its own connections.
func newClient(t *testing.T, c *cluster) (*http.Client, *http.Transport) {
	t.Helper()
	conf, err := tlsOf(c)
	require.NoError(t, err)
	tr := &http.Transport{TLSClientConfig: conf}
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}, tr
}

// send asks the port for /api with token ("": none) and returns the status and
// whether the request went over a connection used before.
func send(t *testing.T, hc *http.Client, c *cluster, token string) (code int, reused bool) {
	t.Helper()
	trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, c.rest.Host+"/api", nil)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := hc.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, res.Body)
	require.NoError(t, res.Body.Close())
	return res.StatusCode, reused
}

// Every request shows the token, also on a connection that showed it before.
func TestConnectKubernetesEveryRequestShowsTheToken(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	c := startConnected(t, cfg)
	hc, tr := newClient(t, c)
	defer tr.CloseIdleConnections()
	code, _ := send(t, hc, c, c.rest.BearerToken)
	require.Equal(t, http.StatusOK, code, "positive control")
	code, reused := send(t, hc, c, "")
	require.True(t, reused, "the same connection")
	assert.Equal(t, http.StatusForbidden, code)
	assert.Len(t, g.requests(), 1, "the second request does not reach the cluster")
}

// The end of a local connection ends its gateway channel, and with it the
// session: kubectl leaves nothing behind.
func TestConnectKubernetesConnectionEndsItsSession(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	c := startConnected(t, cfg)
	hc, tr := newClient(t, c)
	code, _ := send(t, hc, c, c.rest.BearerToken)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, int64(1), g.live.Load(), "open while the connection lives")
	tr.CloseIdleConnections()
	require.Eventually(t, func() bool { return g.live.Load() == 0 }, 5*time.Second, 5*time.Millisecond)
}

// The port of a cluster takes no connection of another OS user (Linux).
func TestConnectKubernetesPeer(t *testing.T) {
	uid := fakePeer(t)
	g, cfg := startCluster(t, clusterInfo, nil)
	c := startConnected(t, cfg)
	uid.Store(4242)
	conf, err := tlsOf(c)
	require.NoError(t, err)
	_, err = tls.Dial("tcp", c.addr, conf) //nolint:noctx // loopback
	require.Error(t, err, "closed before the handshake")
	require.Eventually(t, func() bool {
		return strings.Contains(c.stderr.String(), "prod: local connection refused: peer uid 4242\n")
	}, 5*time.Second, 5*time.Millisecond)
	assert.Zero(t, g.streams.Load())

	uid.Store(int64(os.Getuid()))
	code, _ := get(t, c.rest, "/api")
	assert.Equal(t, http.StatusOK, code, "the user's own connection")
}

// A local client that leaves while the gateway answers the sign gets no channel:
// no session without a request.
func TestConnectKubernetesClientLeftBeforeTheChannel(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	g.hold = make(chan struct{})
	c := startConnected(t, cfg)
	conf, err := tlsOf(c)
	require.NoError(t, err)
	conn, err := tls.Dial("tcp", c.addr, conf) //nolint:noctx // loopback
	require.NoError(t, err)
	_, err = io.WriteString(conn, "GET /api HTTP/1.1\r\nHost: "+c.addr+"\r\nAuthorization: Bearer "+c.rest.BearerToken+"\r\n\r\n")
	require.NoError(t, err)
	sign := "resource " + sshdgram.LocalTokenSign
	require.Eventually(t, func() bool { return slices.Contains(g.told(), sign) }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, conn.Close())
	time.Sleep(100 * time.Millisecond) // the port sees the end
	close(g.hold)

	code, _ := get(t, c.rest, "/api")
	require.Equal(t, http.StatusOK, code, "positive control: the next connection is served")
	assert.Equal(t, []string{"resource", sign, sign, "open"}, g.told())
	assert.NotContains(t, c.stderr.String(), "context canceled")
}

// Only the port of a cluster says that it asks for a token; a site's port sends
// the gateway what a tcp port does.
func TestConnectSignOnlyForAClusterPort(t *testing.T) {
	for name, tc := range map[string]struct {
		info *sshdgram.ResourceInfo
		told []string
	}{
		"tcp":  {tcpInfo, []string{"resource", "open"}},
		"site": {siteInfo, []string{"resource", "open"}},
	} {
		g, cfg := startCluster(t, tc.info, nil)
		r := startRun(t, cfg)
		addr := "127.0.0.1:" + strconv.Itoa(int(cfg.Specs[0].LocalPort))
		require.Eventually(t, func() bool { return strings.Contains(r.stdout.String(), addr) }, 5*time.Second, 5*time.Millisecond)
		var token string
		if m := regexp.MustCompile(`wls_[A-Za-z0-9_-]{43}`).FindString(r.stdout.String()); m != "" {
			token = SessionHeader + ": " + m + "\r\n"
		}
		assert.Contains(t, roundTrip(t, addr, request(addr, token)), "pods", name)
		assert.Equal(t, tc.told, g.told(), name)
		require.NoError(t, r.stop(t))
	}
}

// closedBody is a request body that the port's server has closed when all of it is
// read, as it does when the cluster answers fast.
type closedBody struct{ io.Reader }

func (closedBody) Close() error { return nil }

func (b closedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = http.ErrBodyReadAfterClose
	}
	return n, err
}

// The gateway gets a body that came whole without an error, which would cut the answer.
func TestToGatewayBodyClosed(t *testing.T) {
	in := httptest.NewRequest(http.MethodPost, "/api", nil)
	in.Body, in.ContentLength = closedBody{strings.NewReader("{}")}, 2
	pr := &httputil.ProxyRequest{In: in, Out: in.Clone(t.Context())}
	toGateway(pr)
	b, err := io.ReadAll(pr.Out.Body)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(b))
}
