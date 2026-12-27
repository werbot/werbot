package app

import (
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// Browsers that send and never read, on real servers: a slot is free soon
// after its browser disconnected, and the other browser does not hold up the
// stop of a replica, whichever side of the stream it serves.
func TestStalledBrowserReleasesReplica(t *testing.T) {
	metricsA := freeAddr(t)
	s, _ := startStackEnv(t, func(string) map[string]string { return map[string]string{"WERBOT_METRICS_ADDR": metricsA} })
	gw := s.enrollEdge(t)

	for name, onB := range map[string]struct{ browser, gateway bool }{ // else on A; B is stopped
		"one replica":                   {true, true},
		"stop of the gateway's replica": {false, true},
		"stop of the browser's replica": {true, false},
	} {
		t.Run(name, func(t *testing.T) {
			httpB, tunnelB, metricsB := freeAddr(t), freeAddr(t), freeAddr(t)
			b := startRun(t, []string{"server"}, env(map[string]string{
				"WERBOT_DATABASE_URL": s.pool.Config().ConnString(), "WERBOT_HTTP_ADDR": httpB, "WERBOT_PUBLIC_URL": s.url,
				"WERBOT_WEB_URL":    "http://" + httpB, // the origin of its browsers
				"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": tunnelB, "WERBOT_METRICS_ADDR": metricsB,
				"WERBOT_DATA_DIR": t.TempDir(), "WERBOT_ENV": "development",
			})).healthy(t)
			api, edge, holders := s.url, gw, []string{metricsB}
			if onB.browser {
				api = b.api
			}
			if onB.gateway {
				_, port, err := net.SplitHostPort(tunnelB)
				require.NoError(t, err)
				edge.client, _ = tunnelClient(t, "https://127.0.0.1:"+port, []byte(gw.res.GetCaPem()), withCert(t, gw.key, []byte(gw.res.GetCertPem())))
			}
			if onB.browser != onB.gateway {
				holders = append(holders, metricsA)
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			tickets := s.connectEdge(ctx, t, edge)
			hc := (&stack{url: api}).aliceHTTP(t)
			first := stalledBrowser(ctx, t, api, hc, edge, tickets)
			stalledBrowser(ctx, t, api, hc, edge, tickets)
			for _, addr := range holders {
				require.True(t, holds(t, addr, 2), "both slots are taken")
			}

			require.NoError(t, first.CloseNow())
			for _, addr := range holders {
				require.Eventually(t, func() bool { return holds(t, addr, 1) }, 10*time.Second, 50*time.Millisecond, "a disconnected browser frees its slot")
			}
			start := time.Now()
			b.stop()
			assert.Less(t, time.Since(start), 5*time.Second, "a stalled browser does not delay the stop")
		})
	}
}

// holds reports whether the replica with the metrics address holds n web slots.
func holds(t *testing.T, metrics string, n int) bool {
	t.Helper()
	_, body := get(t, "http://"+metrics+"/metrics")
	return strings.Contains(body, "\nwerbot_relay_streams{kind=\"web\"} "+strconv.Itoa(n)+"\n")
}

// browserStream opens a terminal on "far" at api and returns both ends of it.
func browserStream(ctx context.Context, t *testing.T, api string, hc *http.Client, gw enrolled, tickets <-chan string) (
	*websocket.Conn, *connect.BidiStreamForClient[gatewayv1.StreamRequest, gatewayv1.StreamResponse]) {
	t.Helper()
	browser, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(api, "http")+"/api/terminal?resource=far", &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the body
		HTTPClient: hc, HTTPHeader: http.Header{"Origin": {api}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = browser.CloseNow() })
	st := gw.client.Stream(ctx)
	require.NoError(t, st.Send(&gatewayv1.StreamRequest{Frame: &gatewayv1.StreamFrame{Frame: &gatewayv1.StreamFrame_Open{
		Open: &gatewayv1.StreamOpen{TicketId: nextTicket(t, tickets)}}}}))
	require.NoError(t, st.Send(dataFrame([]byte("ready"))))
	rctx, stop := context.WithTimeout(ctx, wsWait)
	defer stop()
	_, got, err := browser.Read(rctx)
	require.NoError(t, err)
	require.Equal(t, "ready", string(got), "the stream works while the browser reads")
	return browser, st
}

// stalledBrowser is a browserStream whose browser and gateway both send and
// stop reading; it returns once both are blocked.
func stalledBrowser(ctx context.Context, t *testing.T, api string, hc *http.Client, gw enrolled, tickets <-chan string) *websocket.Conn {
	t.Helper()
	browser, st := browserStream(ctx, t, api, hc, gw, tickets)
	sent, chunk := make(chan struct{}), make([]byte, 32<<10)
	_, _ = rand.Read(chunk) // zeros would be compressed to nothing
	flood := func(send func() error) {
		for send() == nil {
			select {
			case sent <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	}
	go flood(func() error { return st.Send(dataFrame(chunk)) })
	go flood(func() error { return browser.Write(ctx, websocket.MessageBinary, chunk) })
	for {
		select {
		case <-sent:
		case <-time.After(time.Second):
			return browser
		}
	}
}
