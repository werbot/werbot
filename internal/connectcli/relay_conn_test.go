package connectcli

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// The relay's end of a connection reads as a reason, never as a bare EOF.
func TestRelayCloseText(t *testing.T) {
	for _, c := range []struct {
		code   websocket.StatusCode
		reason string
		want   string
	}{
		{1000, "closed", "the gateway closed the relayed connection; if you were logging in, the login must finish within 10 seconds"},
		{4004, "not_found", "the gateway is no longer reachable through the server"},
		{4008, "limit", "the server has too many open connections; try again later"},
		{4008, "user_limit", "you have too many connections open through the server; close some and try again"},
		{1011, "error", "the server lost the gateway or could not reach it; try again later"},
	} {
		relay := startRelay(t, false, upgraded(func(ws *websocket.Conn) { _ = ws.Close(c.code, c.reason) }))
		conf := &gossh.ClientConfig{User: "alice+pg", HostKeyCallback: gossh.InsecureIgnoreHostKey()} //nolint:gosec // no key is ever sent
		_, err := DialSSH(t.Context(), relay.endpoint(relay.srv.URL), conf)
		assert.EqualError(t, err, "ssh: handshake failed: "+c.want)
	}

	relay := startRelay(t, false, upgraded(func(ws *websocket.Conn) { _ = ws.Close(1000, "closed") }))
	conn, err := Dial(t.Context(), relay.endpoint(relay.srv.URL))
	require.NoError(t, err)
	conn.(*relayConn).opened = time.Now().Add(-time.Hour)
	_, err = conn.Read(make([]byte, 1))
	assert.EqualError(t, err, "the gateway closed the relayed connection", "long after the login")
}

// werbot proxy tells why the gateway closed a relayed connection, and nothing
// when ssh left first.
func TestProxyRelayClosed(t *testing.T) {
	relay := startRelay(t, false, upgraded(func(ws *websocket.Conn) { _ = ws.Close(1000, "closed") }))
	in, w := io.Pipe()
	t.Cleanup(func() { _ = w.Close() })
	_, done := proxyRun(t.Context(), relay.endpoint(relay.srv.URL), in)
	assert.ErrorContains(t, proxyDone(t, done), "the gateway closed the relayed connection")

	left := startRelay(t, false, upgraded(func(ws *websocket.Conn) {
		_, _, _ = ws.Read(context.Background())
		time.Sleep(50 * time.Millisecond) // the end of the input is seen first, and proxyDrain is not over
		_ = ws.Close(1000, "closed")
	}))
	_, done = proxyRun(t.Context(), left.endpoint(left.srv.URL), strings.NewReader("bye"))
	assert.NoError(t, proxyDone(t, done))
}

// goneConn is a relayed connection that the gateway has closed.
type goneConn struct{ net.Conn }

func (goneConn) Read([]byte) (int, error) { return 0, closedByGateway("closed") }
func (goneConn) CloseWrite() error        { return nil }
func (goneConn) Close() error             { return nil }

// brokenConn is a relayed connection that ended in another way.
type brokenConn struct{ goneConn }

func (brokenConn) Read([]byte) (int, error) { return 0, net.ErrClosed }

// Only a close by the gateway is silent once the input has ended: a lost
// connection is always told.
func TestProxyRelayLost(t *testing.T) {
	assert.ErrorIs(t, copyBoth(t.Context(), brokenConn{}, strings.NewReader(""), io.Discard), net.ErrClosed)
}

// An input that ends right after the gateway closed has left first too.
func TestProxyRelayLeavesTogether(t *testing.T) {
	in, w := io.Pipe()
	time.AfterFunc(50*time.Millisecond, func() { _ = w.Close() }) // the read of goneConn has returned long before
	assert.NoError(t, copyBoth(t.Context(), goneConn{}, in, io.Discard))
}

// The end of ctx ends the wait for the input too: ssh sends SIGHUP when it is done.
func TestProxyRelayStopped(t *testing.T) {
	in, w := io.Pipe()
	t.Cleanup(func() { _ = w.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	assert.NoError(t, copyBoth(ctx, goneConn{}, in, io.Discard))
}

// lostConn refuses writes; its read end comes once the input is given up.
type lostConn struct {
	net.Conn
	gaveUp chan struct{}
}

func (c lostConn) Write([]byte) (int, error) { return 0, net.ErrClosed }
func (c lostConn) CloseWrite() error         { close(c.gaveUp); return nil }
func (c lostConn) Close() error              { return nil }
func (c lostConn) Read([]byte) (int, error) {
	<-c.gaveUp
	return 0, closedByGateway("closed")
}

// A write that fails because the gateway closed is not the end of the input:
// the reason is still told.
func TestProxyRelayWriteFails(t *testing.T) {
	assert.EqualError(t, copyBoth(t.Context(), lostConn{gaveUp: make(chan struct{})}, strings.NewReader("x"), io.Discard), "closed")
	assert.NoError(t, copyBoth(t.Context(), lostConn{gaveUp: make(chan struct{})}, strings.NewReader(""), io.Discard), "ssh left")
}

// The host key of a pool behind the relay is known under the pool's own name;
// another key under it is refused.
func TestHostKeyAddrRelay(t *testing.T) {
	const host = "werbot-relay-" + testPool
	for _, u := range []string{"wss://werbot.example.com" + relayPath, "ws://h:8080/base" + relayPath} {
		assert.Equal(t, host+":22", HostKeyAddr(Endpoint{RelayURL: u}))
		assert.Equal(t, "gw:2222", HostKeyAddr(Endpoint{SSHAddress: "gw", WSURL: "wss://ws/v1/ssh", RelayURL: u}))
		assert.Equal(t, "ws:443", HostKeyAddr(Endpoint{WSURL: "wss://ws/v1/ssh", RelayURL: u}))
	}
	for _, u := range []string{"", "wss://h/v1/ssh/", "wss://h/v1/ssh/a%0Ab", "://"} {
		assert.Empty(t, HostKeyAddr(Endpoint{RelayURL: u}), u)
	}

	key := newKey(t)
	f := startFake(t, key.PublicKey(), tcpInfo)
	relay := startRelay(t, false, upgraded(toSSHServer(f.addr)))
	path := filepath.Join(t.TempDir(), "known_hosts")
	conf := &gossh.ClientConfig{User: "alice+pg", Auth: []gossh.AuthMethod{gossh.PublicKeys(key)}, HostKeyCallback: hostKeyCallback(path)}
	know := func(k gossh.PublicKey) {
		require.NoError(t, os.WriteFile(path, []byte(knownhosts.Line([]string{host}, k)+"\n"), 0o600))
	}
	know(f.hostKey.PublicKey())
	c, err := DialSSH(t.Context(), relay.endpoint(relay.srv.URL), conf)
	require.NoError(t, err)
	_, refusal, err := RequestResource(c)
	require.NoError(t, err)
	assert.Empty(t, refusal)
	require.NoError(t, c.Close())

	know(newKey(t).PublicKey())
	_, err = DialSSH(t.Context(), relay.endpoint(relay.srv.URL), conf)
	assert.ErrorIs(t, err, errHostKeyMismatch)
}

// Run reaches a relay-only pool and dials it again after a drop.
func TestConnectRelay(t *testing.T) {
	port := freePortNum(t)
	f, cfg := testSetup(t, tcpInfo, strconv.Itoa(int(port))+":pg")
	relay := startRelay(t, false, upgraded(toSSHServer(f.addr)))
	ep := relay.endpoint(relay.srv.URL)
	cfg.Gateway, cfg.RelayURL, cfg.HTTPClient = "", ep.RelayURL, ep.HTTPClient
	r := startRun(t, cfg)
	addr := r.ready(t, "pg", port, "tcp")
	pingEventually(t, addr)
	f.drop()
	require.Eventually(t, func() bool { return strings.Contains(r.stderr.String(), "pg: reconnected\n") }, 5*time.Second, 10*time.Millisecond)
	pingEventually(t, addr)
}
