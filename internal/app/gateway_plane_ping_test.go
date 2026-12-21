package app

import (
	"context"
	"crypto/rand"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The server pings a silent gateway. One that is there answers by itself and
// keeps its connection; one whose machine is gone during an upload loses it, so
// the slot of the browser is free.
func TestDeadGatewayFreesSlot(t *testing.T) {
	old := tunnelPing
	tunnelPing = time.Second
	t.Cleanup(func() { tunnelPing = old }) // after the servers stopped
	metrics := freeAddr(t)
	s, hc := startStackEnv(t, func(string) map[string]string { return map[string]string{"WERBOT_METRICS_ADDR": metrics} })
	gw := s.enrollEdge(t)
	u, err := url.Parse(gw.res.GetTunnelUrl())
	require.NoError(t, err)
	link := startLink(t, u.Port())
	gw.client, _ = tunnelClient(t, "https://"+link.addr, []byte(gw.res.GetCaPem()), withCert(t, gw.key, []byte(gw.res.GetCertPem())))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tickets := s.connectEdge(ctx, t, gw)

	sent := link.sent.Load()
	require.Eventually(t, func() bool { return link.sent.Load() >= sent+4 }, 10*tunnelPing, 50*time.Millisecond, "the gateway answers four pings")
	browser, st := browserStream(ctx, t, s.url, hc, gw, tickets)
	require.EqualValues(t, 1, link.conns.Load(), "on the connection it had")

	var frames atomic.Int64
	go func() {
		for {
			if _, err := st.Receive(); err != nil {
				return
			}
			frames.Add(1)
		}
	}()
	go func() {
		chunk := make([]byte, 32<<10)
		_, _ = rand.Read(chunk) // zeros would be compressed to nothing
		for {
			if browser.Write(ctx, websocket.MessageBinary, chunk) != nil {
				return
			}
		}
	}()
	require.Eventually(t, func() bool { return frames.Load() > 8 }, wsWait, time.Millisecond, "the upload runs")
	require.True(t, holds(t, metrics, 1))
	link.dead.Store(true)
	assert.Eventually(t, func() bool { return holds(t, metrics, 0) }, 10*tunnelPing, 50*time.Millisecond, "the slot is free")
}

// netLink is the network between a gateway and the tunnel port of the server.
// Once dead is set it passes nothing and closes nothing.
type netLink struct {
	addr        string
	conns, sent atomic.Int64 // connections and packets of the gateway
	dead        atomic.Bool
}

func startLink(t *testing.T, port string) *netLink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	l := &netLink{addr: ln.Addr().String()}
	done := make(chan struct{})
	var wg sync.WaitGroup
	pass := func(dst, src net.Conn, n *atomic.Int64) {
		defer func() { _ = dst.Close(); _ = src.Close() }()
		buf := make([]byte, 32<<10)
		for {
			k, err := src.Read(buf)
			if l.dead.Load() {
				<-done
				return
			}
			if err != nil {
				return
			}
			n.Add(1)
			if _, err := dst.Write(buf[:k]); err != nil {
				return
			}
		}
	}
	wg.Go(func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", "127.0.0.1:"+port)
			if err != nil {
				_ = client.Close()
				continue
			}
			l.conns.Add(1)
			var received atomic.Int64
			wg.Go(func() { pass(server, client, &l.sent) })
			wg.Go(func() { pass(client, server, &received) })
			wg.Go(func() { <-done; _ = client.Close(); _ = server.Close() })
		}
	})
	t.Cleanup(func() { close(done); _ = ln.Close(); wg.Wait() })
	return l
}
