package redisconnector

import (
	"context"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

func TestConnectorRegistered(t *testing.T) {
	c, ok := gateway.LookupConnector("redis")
	require.True(t, ok)
	assert.Equal(t, []gateway.Kind{gateway.KindStream}, c.Kinds())
}

// TestDialsTarget: the connector dials through Session.Dial, so Open
// checks its host against DenyLocalTargets (Ruling C11).
func TestDialsTarget(t *testing.T) {
	var c gateway.Connector = Connector{}
	_, ok := c.(gateway.TargetDialer)
	require.True(t, ok)
}

// TestDialUsesSessionDialer: the session and an approved write dial the
// resource's host and port over tcp through the session's dialer only.
func TestDialUsesSessionDialer(t *testing.T) {
	f := startFake(t)
	var mu sync.Mutex
	var dials []string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dials = append(dials, network+" "+addr)
		mu.Unlock()
		return tcpDial(ctx, network, addr)
	}
	var creds []string
	g := startGW(t, f.addr, gwOpts{dial: dial, hooks: writeHooks(&creds), secret: agentPass})
	c := g.client(t)
	c.do(t, "SELECT", "3")
	require.Equal(t, "+OK\r\n", c.do(t, "SET", "k", "v"))
	require.NoError(t, c.close(t, g))
	assert.Equal(t, []string{"tcp " + f.addr, "tcp " + f.addr}, dials)
}

// TestConnectorLifecycle: a cancel ends Serve within a second without an
// error, its goroutines end, querylog lines are written and the session
// password is in no error.
func TestConnectorLifecycle(t *testing.T) {
	f := startFake(t)
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(t.Context())
	srv, cli := net.Pipe()
	rec := &connectortest.MemRecording{}
	s := &gateway.Session{Resource: gateway.Resource{Name: "cache", Type: "redis", Config: configOf(t, f.addr, nil)},
		Stream: srv, Recording: rec, Dial: tcpDial, Secret: gateway.Secret{Kind: "password", Value: []byte(appPass)}}
	done := make(chan error, 1)
	go func() { done <- Connector{}.Serve(ctx, s) }()
	c := newClient(cli)
	require.Equal(t, "+PONG\r\n", c.do(t, "PING"))
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not end within a second of the cancel")
	}
	_ = cli.Close()
	require.NotEmpty(t, rec.Entries(), "the querylog got the session's lines")
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= before+2 }, 2*time.Second, 10*time.Millisecond,
		"the session's goroutines end")

	g := startGW(t, f.addr, gwOpts{secret: "x" + appPass})
	c = g.client(t)
	c.read(t)
	c.eof(t)
	err := g.ended(t)
	require.Error(t, err)
	if strings.Contains(err.Error(), appPass) {
		t.Fatal("the session error holds the password")
	}
}
