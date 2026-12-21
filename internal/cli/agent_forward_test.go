package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connectcli"
)

// lockedBuffer is a buffer the child, the forwarder and connect write to at once.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// dialPort connects to the port of f that leads to ep.
func dialPort(t *testing.T, f *forwarder, ep connectcli.Endpoint) net.Conn {
	t.Helper()
	port, ok := f.port(ep)
	require.True(t, ok)
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(10*time.Second)))
	return c
}

// echo is a gateway that sends every byte back.
func echo(context.Context, connectcli.Endpoint) (net.Conn, error) {
	c, gw := net.Pipe()
	go func() { _, _ = io.Copy(gw, gw); _ = gw.Close() }()
	return c, nil
}

func pingPong(t *testing.T, c net.Conn) {
	t.Helper()
	_, err := io.WriteString(c, "ping")
	require.NoError(t, err)
	got := make([]byte, 4)
	_, err = io.ReadFull(c, got)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(got))
}

// Resources of one pool share a port, which is on 127.0.0.1 only and leads to
// that pool; a pool without a relay gets none.
func TestAgentForwarder(t *testing.T) {
	relayed, other := connectcli.Endpoint{SSHAddress: "gw.example.com:2222", RelayURL: relayGateway}, connectcli.Endpoint{RelayURL: relayGateway}
	direct := connectcli.Endpoint{SSHAddress: "gw.example.com:2222"}
	dialed := make(chan connectcli.Endpoint, 100)
	f, err := startForwarder(t.Context(), []connectcli.Endpoint{relayed, direct, relayed, other}, func(ctx context.Context, ep connectcli.Endpoint) (net.Conn, error) {
		dialed <- ep
		return echo(ctx, ep)
	}, io.Discard)
	require.NoError(t, err)
	defer f.Close()
	assert.Len(t, f.ports, 2)
	_, ok := f.port(direct)
	assert.False(t, ok)

	for _, ep := range []connectcli.Endpoint{relayed, other} {
		pingPong(t, dialPort(t, f, ep))
		assert.Equal(t, ep, <-dialed)
	}
	port, _ := f.port(relayed)
	assert.Empty(t, reachableElsewhere(t, port), "the port is on 127.0.0.1 only")
}

// reachableElsewhere are the other addresses of this host that answer on port.
func reachableElsewhere(t *testing.T, port int) []string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	var open []string
	for _, a := range addrs {
		ip := a.(*net.IPNet).IP
		if ip.String() == "127.0.0.1" || ip.IsLinkLocalUnicast() {
			continue
		}
		c, err := net.DialTimeout("tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)), 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			open = append(open, ip.String())
		}
	}
	return open
}

// The end of the run closes the port, the open connections and a dial that is
// still going; Close returns when all of it is gone.
func TestAgentForwarderLifetime(t *testing.T) {
	ep := connectcli.Endpoint{RelayURL: relayGateway}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stuck := make(chan struct{}, 1)
	first := make(chan struct{}, 1)
	first <- struct{}{}
	f, err := startForwarder(ctx, []connectcli.Endpoint{ep}, func(ctx context.Context, ep connectcli.Endpoint) (net.Conn, error) {
		select {
		case <-first:
			return echo(ctx, ep)
		default:
		}
		stuck <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}, io.Discard)
	require.NoError(t, err)
	open := dialPort(t, f, ep)
	pingPong(t, open)
	dialing := dialPort(t, f, ep)
	<-stuck

	cancel()
	closed := make(chan struct{})
	go func() { f.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	for _, c := range []net.Conn{open, dialing} {
		_, err := c.Read(make([]byte, 1))
		require.Error(t, err)
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
	}
	_, err = net.Dial("tcp", open.RemoteAddr().String())
	assert.Error(t, err, "the port is closed")
}

// At most maxForwards connections are open at once; the next one is closed
// without a dial and a freed place is used again.
func TestAgentForwarderLimit(t *testing.T) {
	ep := connectcli.Endpoint{RelayURL: relayGateway}
	errOut := &lockedBuffer{}
	dials := make(chan struct{}, 2*maxForwards)
	f, err := startForwarder(t.Context(), []connectcli.Endpoint{ep}, func(ctx context.Context, ep connectcli.Endpoint) (net.Conn, error) {
		dials <- struct{}{}
		return echo(ctx, ep)
	}, errOut)
	require.NoError(t, err)
	defer f.Close()
	var conns []net.Conn
	for range maxForwards {
		c := dialPort(t, f, ep)
		pingPong(t, c)
		conns = append(conns, c)
	}
	for range 2 {
		_, err = dialPort(t, f, ep).Read(make([]byte, 1))
		require.Error(t, err)
	}
	assert.Len(t, dials, maxForwards)
	assert.Equal(t, "werbot: too many open connections through this agent run (at most 64)\n", errOut.String())

	require.NoError(t, conns[0].Close())
	require.Eventually(t, func() bool { return len(f.slots) < maxForwards }, 5*time.Second, time.Millisecond)
	pingPong(t, dialPort(t, f, ep))
}

// ending is a gateway connection whose reads end with err.
type ending struct {
	net.Conn
	err error
}

func (c ending) Read([]byte) (int, error) { return 0, c.err }

// A failed dial closes the connection. Its reason and the reason of an end by
// the gateway are printed, the same one once; a regular end is silent.
func TestAgentForwarderReasons(t *testing.T) {
	ep := connectcli.Endpoint{RelayURL: relayGateway}
	errOut := &lockedBuffer{}
	next := make(chan func() (net.Conn, error), 1)
	f, err := startForwarder(t.Context(), []connectcli.Endpoint{ep}, func(context.Context, connectcli.Endpoint) (net.Conn, error) { return (<-next)() }, errOut)
	require.NoError(t, err)
	defer f.Close()
	ends := func(err error) func() (net.Conn, error) {
		return func() (net.Conn, error) { c, _ := net.Pipe(); return ending{c, err}, nil }
	}
	refused := func() (net.Conn, error) { return nil, errors.New("no way") }
	reset := func(port int) error { // each connection has its own local port
		return &net.OpError{Op: "read", Net: "tcp", Source: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 2222}, Err: errors.New("connection reset by peer")}
	}
	broken := func(port int) func() (net.Conn, error) { // a dial that ends with a reset
		return func() (net.Conn, error) { return nil, fmt.Errorf("relay wss://a: %w", reset(port)) }
	}
	for _, step := range []struct {
		dial func() (net.Conn, error)
		want string
	}{
		{refused, "werbot: no way\n"},
		{refused, "werbot: no way\n"},
		{ends(io.EOF), "werbot: no way\n"},
		{ends(errors.New("lost")), "werbot: no way\nwerbot: lost\n"},
		{ends(reset(1)), "werbot: no way\nwerbot: lost\nwerbot: read tcp 192.0.2.1:2222: connection reset by peer\n"},
		{ends(reset(2)), "werbot: no way\nwerbot: lost\nwerbot: read tcp 192.0.2.1:2222: connection reset by peer\n"},
		{broken(3), "werbot: no way\nwerbot: lost\nwerbot: read tcp 192.0.2.1:2222: connection reset by peer\nwerbot: relay wss://a: read tcp 192.0.2.1:2222: connection reset by peer\n"},
		{broken(4), "werbot: no way\nwerbot: lost\nwerbot: read tcp 192.0.2.1:2222: connection reset by peer\nwerbot: relay wss://a: read tcp 192.0.2.1:2222: connection reset by peer\n"},
	} {
		next <- step.dial
		_, err := dialPort(t, f, ep).Read(make([]byte, 1))
		require.Error(t, err)
		require.Eventually(t, func() bool { return len(f.slots) == 0 }, 5*time.Second, time.Millisecond)
		assert.Equal(t, step.want, errOut.String())
	}

	// the client leaves first: the end of the gateway connection is no news
	next <- func() (net.Conn, error) { return echo(t.Context(), ep) }
	c := dialPort(t, f, ep)
	pingPong(t, c)
	require.NoError(t, c.Close())
	require.Eventually(t, func() bool { return len(f.slots) == 0 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, 4, strings.Count(errOut.String(), "\n"), errOut)
}

// Texts that alternate are printed once each, and again after repeatAfter.
func TestAgentForwarderRepeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		f, err := startForwarder(t.Context(), nil, nil, &out)
		require.NoError(t, err)
		defer f.Close()
		for range 3 {
			f.report(errors.New("a"))
			f.report(errors.New("b"))
		}
		assert.Equal(t, "werbot: a\nwerbot: b\n", out.String())
		time.Sleep(repeatAfter)
		f.report(errors.New("a"))
		assert.Equal(t, "werbot: a\nwerbot: b\nwerbot: a\n", out.String())
	})
}
